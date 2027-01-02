package e2e_test

// SPA-18298: an identity event is about a person, and one Paca process serves
// several tenants, each with its own database. The webhook used to change the
// primary's database only and answer 200, so a person locked in Vortex kept
// their account in every other tenant.
//
// These tests start the real application (bootstrap.New) with three tenants and
// the non-superuser request role, so row-level security is in force: a tenant
// reached with another tenant's key would show no row at all.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/Paca-AI/api/internal/bootstrap"
	"github.com/Paca-AI/api/internal/config"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/database"
	pgRepo "github.com/Paca-AI/api/internal/repository/postgres"
)

const (
	webhookSecret  = "e2e-webhook-secret"
	webhookAppRole = "paca_app_webhook"
)

// identityStub is the identity service's GET /internal/users.
type identityStub struct {
	mu      sync.Mutex
	tenants map[string][]string // active person -> tenants they belong to
	asked   int
	down    bool // answer 503, as an identity service in trouble does
}

func (s *identityStub) setDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

func (s *identityStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	if s.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	id := r.URL.Query().Get("ids")
	rows := []map[string]any{}
	if tenants, ok := s.tenants[id]; ok {
		rows = append(rows, map[string]any{"id": id, "status": "active", "tenants": tenants})
	}
	_ = json.NewEncoder(w).Encode(rows)
}

// activate makes identity list the person as active in tenants.
func (s *identityStub) activate(id string, tenants ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tenants[id] = tenants
	s.asked = 0
}

func (s *identityStub) timesAsked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked
}

// multiTenantApp is a running API that serves galaxy (primary), beta and gamma.
type multiTenantApp struct {
	base     string
	dbs      map[string]*sqlx.DB // owner pools, one per tenant
	identity *identityStub
}

func startMultiTenantApp(t *testing.T, extra ...map[string]string) *multiTenantApp {
	t.Helper()
	app, cfg := prepareMultiTenantApp(t, extra...)
	app.run(t, cfg)
	return app
}

// run serves the application until the test ends.
func (app *multiTenantApp) run(t *testing.T, cfg *config.Config) {
	t.Helper()
	api, err := bootstrap.New(cfg)
	if err != nil {
		t.Fatalf("start the application: %v", err)
	}
	go func() { _ = api.Run() }()
	// Not waited for: each background consumer takes up to five seconds to stop,
	// one after the other, and nothing here depends on them.
	t.Cleanup(func() { go func() { _ = api.Shutdown(context.Background()) }() })
	app.waitReady(t)
}

// prepareMultiTenantApp makes three empty databases and the configuration, and
// starts nothing.
func prepareMultiTenantApp(t *testing.T, extra ...map[string]string) (*multiTenantApp, *config.Config) {
	t.Helper()
	if os.Getenv("PACA_E2E") != "1" {
		t.Skip("set PACA_E2E=1 to run e2e tests (requires Docker)")
	}
	checkDockerAvailable(t)
	if sharedMinIOEndpoint == "" {
		t.Skip("MinIO is not available; the application does not start without it")
	}
	quiet := slog.New(slog.DiscardHandler)

	admin, err := database.Open(database.Config{DSN: sharedPGDSN}, quiet)
	if err != nil {
		t.Fatalf("open admin database: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	app := &multiTenantApp{dbs: map[string]*sqlx.DB{}, identity: &identityStub{tenants: map[string][]string{}}}
	base := fmt.Sprintf("webhook_%04d", testDBSeq.Add(1))
	dsnOf := func(name string) string { return strings.Replace(sharedPGDSN, "/testdb?", "/"+name+"?", 1) }
	for tenant, name := range map[string]string{"galaxy": base, "beta": base + "_beta", "gamma": base + "_gamma"} {
		if _, err := admin.ExecContext(t.Context(), fmt.Sprintf(`CREATE DATABASE %q`, name)); err != nil {
			t.Fatalf("create database %s: %v", name, err)
		}
		t.Cleanup(func() {
			_, _ = admin.ExecContext(context.Background(), fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, name))
		})
		db, err := database.Open(database.Config{DSN: dsnOf(name), Tenant: tenant}, quiet)
		if err != nil {
			t.Fatalf("open database %s: %v", name, err)
		}
		t.Cleanup(func() { _ = db.Close() })
		app.dbs[tenant] = db
	}

	identity := httptest.NewServer(app.identity)
	t.Cleanup(identity.Close)

	port := freePort(t)
	for key, value := range map[string]string{
		"ENV":                            "production",
		"PORT":                           port,
		"DATABASE_URL":                   dsnOf(base),
		"DB_APP_ROLE":                    webhookAppRole,
		"REDIS_URL":                      strings.TrimSuffix(sharedRedisURL, "/0") + "/10",
		"OIDC_TENANT":                    "galaxy",
		"PACA_TENANTS":                   "galaxy,beta,gamma",
		"JWT_SECRET":                     e2eJWTSecret,
		"ADMIN_USERNAME":                 "admin",
		"ADMIN_PASSWORD":                 "e2e-admin-password",
		"STORAGE_ENDPOINT":               "http://" + sharedMinIOEndpoint,
		"STORAGE_BUCKET":                 "paca-webhook-e2e",
		"STORAGE_ACCESS_KEY_ID":          "minioadmin",
		"STORAGE_SECRET_ACCESS_KEY":      "minioadmin",
		"VORTEX_WEBHOOK_SECRET":          webhookSecret,
		"GALAXY_IDENTITY_URL":            identity.URL,
		"GALAXY_INTERNAL_SERVICE_SECRET": "e2e-service-secret",
	} {
		t.Setenv(key, value)
	}
	for _, settings := range extra {
		for key, value := range settings {
			t.Setenv(key, value)
		}
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	app.base = "http://127.0.0.1:" + port
	return app, cfg
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	defer func() { _ = l.Close() }()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func (a *multiTenantApp) waitReady(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		req := mustRequest(t.Context(), t, http.MethodGet, a.base+"/api/healthz", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			return
		}
	}
	t.Fatal("the application did not start listening")
}

// addAccount creates an active account in one tenant. An empty subject leaves
// it unlinked: known by its email only.
func (a *multiTenantApp) addAccount(t *testing.T, tenant, subject, email string) uuid.UUID {
	t.Helper()
	db := a.dbs[tenant]
	role, err := pgRepo.NewGlobalRoleRepository(db).FindByName(t.Context(), userdom.RoleUser)
	if err != nil {
		t.Fatalf("%s: find role: %v", tenant, err)
	}
	users := pgRepo.NewUserRepository(db)
	id := uuid.New()
	now := time.Now()
	if err := users.Create(t.Context(), &userdom.User{
		ID: id, Username: "person-" + id.String()[:8], PasswordHash: "x", FullName: "Person",
		RoleID: role.ID, Role: role.Name, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("%s: create account: %v", tenant, err)
	}
	if err := users.SetOIDCIdentity(t.Context(), id, email, subject); err != nil {
		t.Fatalf("%s: link account: %v", tenant, err)
	}
	return id
}

// addEverywhere gives the person an account in each of the three tenants.
func (a *multiTenantApp) addEverywhere(t *testing.T, subject, email string) map[string]uuid.UUID {
	t.Helper()
	ids := map[string]uuid.UUID{}
	for tenant := range a.dbs {
		ids[tenant] = a.addAccount(t, tenant, subject, email)
	}
	return ids
}

func (a *multiTenantApp) wantActive(t *testing.T, tenant string, id uuid.UUID, want bool) {
	t.Helper()
	var active bool
	if err := a.dbs[tenant].GetContext(t.Context(), &active,
		`SELECT deleted_at IS NULL FROM users WHERE id = $1`, id.String()); err != nil {
		t.Fatalf("%s: read account: %v", tenant, err)
	}
	if active != want {
		t.Errorf("%s: account active = %v, want %v", tenant, active, want)
	}
}

// deliver sends a correctly signed user.changed event.
func (a *multiTenantApp) deliver(t *testing.T, eventID, subject, email, status string) (int, string) {
	t.Helper()
	body := jsonBody(t, map[string]any{
		"type": "user.changed", "_id": eventID, "user_id": subject, "email": email, "status": status,
	})
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(webhookSecret))
	mac.Write([]byte(ts + "." + body.String()))
	req := mustRequest(t.Context(), t, http.MethodPost, a.base+"/api/v1/nexus/webhook", body)
	req.Header.Set("X-Nexus-Timestamp", ts)
	req.Header.Set("X-Nexus-Signature", hex.EncodeToString(mac.Sum(nil)))
	resp := mustDo(t, http.DefaultClient, req)
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	return resp.StatusCode, string(answer)
}

func TestE2EIdentityWebhook_EveryTenant(t *testing.T) {
	app := startMultiTenantApp(t)

	t.Run("a locked person is closed in every tenant and reopened where they still belong", func(t *testing.T) {
		const subject, email = "person-everywhere", "everywhere@example.test"
		ids := app.addEverywhere(t, subject, email)

		if status, answer := app.deliver(t, "lock-1", subject, email, "suspended"); status != http.StatusOK {
			t.Fatalf("lock: %d %s", status, answer)
		}
		for tenant, id := range ids {
			app.wantActive(t, tenant, id, false)
		}

		app.identity.activate(subject, "galaxy", "beta") // left gamma meanwhile
		if status, answer := app.deliver(t, "unlock-1", subject, email, "active"); status != http.StatusOK {
			t.Fatalf("unlock: %d %s", status, answer)
		}
		app.wantActive(t, "galaxy", ids["galaxy"], true)
		app.wantActive(t, "beta", ids["beta"], true)
		app.wantActive(t, "gamma", ids["gamma"], false)
		if n := app.identity.timesAsked(); n != 1 {
			t.Errorf("identity was asked %d times for one event, want 1", n)
		}
	})

	t.Run("an account only in another tenant is closed", func(t *testing.T) {
		id := app.addAccount(t, "beta", "person-beta", "beta@example.test")
		status, answer := app.deliver(t, "lock-2", "person-beta", "beta@example.test", "suspended")
		if status != http.StatusOK || !strings.Contains(answer, "deprovisioned") {
			t.Errorf("lock: %d %s", status, answer)
		}
		app.wantActive(t, "beta", id, false)
	})

	t.Run("an unlinked account is matched by email in the primary only", func(t *testing.T) {
		const email = "unlinked@example.test"
		primary := app.addAccount(t, "galaxy", "", email)
		other := app.addAccount(t, "beta", "", email)
		if status, answer := app.deliver(t, "lock-3", "person-unlinked", email, "suspended"); status != http.StatusOK {
			t.Fatalf("lock: %d %s", status, answer)
		}
		app.wantActive(t, "galaxy", primary, false)
		app.wantActive(t, "beta", other, true)
	})

	t.Run("one failing tenant holds back no other and the event is sent again", func(t *testing.T) {
		const subject, email = "person-retry", "retry@example.test"
		ids := app.addEverywhere(t, subject, email)
		onBeta := func(query string) {
			if _, err := app.dbs["beta"].ExecContext(t.Context(), query); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
		}

		onBeta(`REVOKE UPDATE ON users FROM ` + webhookAppRole)
		if status, answer := app.deliver(t, "lock-4", subject, email, "suspended"); status < 500 {
			t.Errorf("a tenant failed but the event was answered %d %s", status, answer)
		}
		app.wantActive(t, "galaxy", ids["galaxy"], false)
		app.wantActive(t, "beta", ids["beta"], true)
		app.wantActive(t, "gamma", ids["gamma"], false)

		onBeta(`GRANT UPDATE ON users TO ` + webhookAppRole)
		if status, answer := app.deliver(t, "lock-4", subject, email, "suspended"); status != http.StatusOK {
			t.Fatalf("redelivery: %d %s", status, answer)
		}
		app.wantActive(t, "beta", ids["beta"], false)
	})
}
