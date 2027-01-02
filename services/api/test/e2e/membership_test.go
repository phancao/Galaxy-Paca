package e2e_test

// SPA-18987: an account works only while its owner is an active member of that
// very company. These tests start the real application with three tenants, so
// they fail if bootstrap stops handing the check to sessions, keys, the webhook
// or the directory's door.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	apikeydom "github.com/Paca-AI/api/internal/domain/apikey"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
	pgRepo "github.com/Paca-AI/api/internal/repository/postgres"
)

var withVortexSignIn = map[string]string{
	"OIDC_ISSUER":        "https://portal.example.test",
	"OIDC_CLIENT_ID":     "paca",
	"OIDC_CLIENT_SECRET": "e2e-client-secret",
	"OIDC_REDIRECT_URL":  "https://paca.example.test/callback",
}

// send performs a request and returns the status, the body and the refresh
// token it set, if any.
func (a *multiTenantApp) send(t *testing.T, method, path string, header http.Header, body io.Reader) (int, string, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, a.base+path, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp := mustDo(t, http.DefaultClient, req)
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(text), cookieValue(resp, "refresh_token")
}

// session is a browser signed in to one tenant.
func (a *multiTenantApp) session(t *testing.T, tenant string, id uuid.UUID) string {
	t.Helper()
	token, err := jwttoken.New(e2eJWTSecret, e2eAccessTTL, e2eRefreshTTL).ForTenant(tenant).
		IssueRefreshWithTTL(id.String(), "person", userdom.RoleUser, uuid.NewString(), true, e2eRefreshTTL)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (a *multiTenantApp) refresh(t *testing.T, token string) (int, string, string) {
	t.Helper()
	return a.send(t, http.MethodPost, "/api/v1/auth/refresh", http.Header{"Cookie": {"refresh_token=" + token}}, nil)
}

// apiKey stores a key of the account and returns it raw.
func (a *multiTenantApp) apiKey(t *testing.T, tenant string, owner uuid.UUID) string {
	t.Helper()
	return a.apiKeyFrom(t, tenant, owner, time.Now())
}

// apiKeyFrom is apiKey for a key created at the given moment.
func (a *multiTenantApp) apiKeyFrom(t *testing.T, tenant string, owner uuid.UUID, at time.Time) string {
	t.Helper()
	raw := fmt.Sprintf("paca_%s_%s%s", tenant, strings.ReplaceAll(uuid.NewString(), "-", ""), strings.ReplaceAll(uuid.NewString(), "-", ""))
	hash := sha256.Sum256([]byte(raw))
	err := pgRepo.NewAPIKeyRepository(a.dbs[tenant]).Create(t.Context(), &apikeydom.APIKey{
		ID: uuid.New(), UserID: owner, Name: "e2e", KeyPrefix: "e2e", CreatedAt: at,
	}, hex.EncodeToString(hash[:]))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (a *multiTenantApp) useKey(t *testing.T, key string) int {
	t.Helper()
	status, _, _ := a.send(t, http.MethodGet, "/api/v1/users/me", http.Header{"X-Api-Key": {key}}, nil)
	return status
}

func (a *multiTenantApp) countAccounts(t *testing.T, tenant, subject string) int {
	t.Helper()
	var n int
	if err := a.dbs[tenant].GetContext(t.Context(), &n, `SELECT COUNT(*) FROM users WHERE oidc_sub = $1`, subject); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestE2EMembership(t *testing.T) {
	const bearerAudience = "https://portal.example.test/paca-mcp"
	issuer, sign := e2eJWKSIssuer(t)
	app := startMultiTenantApp(t, withVortexSignIn, map[string]string{
		"GALAXY_TRUSTED_ISSUER": issuer, "GALAXY_BEARER_AUDIENCE": bearerAudience,
		"AUTH_LOCAL_LOGIN_ENABLED": "true",
	})

	t.Run("a session lasts as long as the membership", func(t *testing.T) {
		const subject = "9aff86cd-4f98-5a42-97bd-6e6b0f71a672"
		id := app.addAccount(t, "beta", subject, "session@example.test")
		app.identity.activate(subject, "home", "beta") // a guest: home is another company
		token := app.session(t, "beta", id)

		app.identity.setDown(true)
		for range 2 {
			status, answer, next := app.refresh(t, token)
			if status != http.StatusServiceUnavailable || !strings.Contains(answer, "AUTH_MEMBERSHIP_UNAVAILABLE") {
				t.Fatalf("identity down: %d %s", status, answer)
			}
			if next != "" {
				t.Error("the session's cookie was touched")
			}
		}
		app.identity.setDown(false)
		status, answer, next := app.refresh(t, token)
		if status != http.StatusOK {
			t.Fatalf("identity back, same token: %d %s", status, answer)
		}

		app.identity.activate(subject, "home")
		if status, answer, _ := app.refresh(t, next); status != http.StatusUnauthorized {
			t.Errorf("left the company: %d %s", status, answer)
		}
	})

	t.Run("an API key lasts as long as the membership", func(t *testing.T) {
		const subject = "c4514275-26b7-5d95-9b0c-91c997e8332a"
		id := app.addAccount(t, "beta", subject, "key@example.test")
		key := app.apiKey(t, "beta", id)
		want := func(step string, want int) {
			t.Helper()
			if got := app.useKey(t, key); got != want {
				t.Errorf("%s: %d, want %d", step, got, want)
			}
		}

		app.identity.setDown(true)
		want("identity down, never asked before", http.StatusServiceUnavailable)
		app.identity.setDown(false)
		app.identity.activate(subject, "beta")
		want("member", http.StatusOK)
		app.identity.setDown(true)
		want("identity down, a yes is remembered", http.StatusOK)
		app.identity.setDown(false)
		app.identity.activate(subject, "home")
		want("left the company", http.StatusUnauthorized)

		app.identity.activate(subject, "beta")
		want("back", http.StatusOK)
		if err := pgRepo.NewUserRepository(app.dbs["beta"]).Delete(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		want("account closed in Paca", http.StatusUnauthorized)
	})

	t.Run("a platform token and a password need the membership too", func(t *testing.T) {
		const subject = "c9ac37b1-8de3-5172-a47f-c7d8177d11be"
		app.addAccount(t, "beta", subject, "token@example.test")
		useToken := func() int {
			t.Helper()
			token := sign(jwt.MapClaims{"sub": subject, "aud": bearerAudience, "tenant": "beta"})
			status, _, _ := app.send(t, http.MethodGet, "/api/v1/users/me", http.Header{"Authorization": {"Bearer " + token}}, nil)
			return status
		}

		// The password signs in to the primary tenant.
		id := app.addAccount(t, "galaxy", subject, "token@example.test")
		hash, err := bcrypt.GenerateFromPassword([]byte("password-1"), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := app.dbs["galaxy"].ExecContext(t.Context(),
			`UPDATE users SET username = 'by-password', password_hash = $1 WHERE id = $2`, string(hash), id.String()); err != nil {
			t.Fatal(err)
		}
		usePassword := func() int {
			t.Helper()
			status, _, _ := app.send(t, http.MethodPost, "/api/v1/auth/login", http.Header{"Content-Type": {"application/json"}},
				jsonBody(t, map[string]any{"username": "by-password", "password": "password-1"}))
			return status
		}
		want := func(step string, token, password int) {
			t.Helper()
			if got := useToken(); got != token {
				t.Errorf("%s: token %d, want %d", step, got, token)
			}
			if got := usePassword(); got != password {
				t.Errorf("%s: password %d, want %d", step, got, password)
			}
		}

		app.identity.setDown(true)
		want("identity down", http.StatusServiceUnavailable, http.StatusServiceUnavailable)
		app.identity.setDown(false)
		app.identity.activate(subject, "galaxy", "beta")
		want("member of both", http.StatusOK, http.StatusOK)
		app.identity.activate(subject, "galaxy")
		want("left beta", http.StatusUnauthorized, http.StatusOK)
		app.identity.activate(subject, "beta")
		want("left galaxy", http.StatusOK, http.StatusForbidden)
	})

	t.Run("leaving one company closes that account only, and returning reopens it", func(t *testing.T) {
		const subject, email = "36a92a4a-2fdd-5c88-869f-91eb9fd51009", "leaves@example.test"
		ids := app.addEverywhere(t, subject, email)
		step := func(event string, galaxy, beta, gamma bool, tenants ...string) {
			t.Helper()
			app.identity.activate(subject, tenants...)
			if status, answer := app.deliver(t, event, subject, email, "active"); status != http.StatusOK {
				t.Fatalf("%s: %d %s", event, status, answer)
			}
			app.wantActive(t, "galaxy", ids["galaxy"], galaxy)
			app.wantActive(t, "beta", ids["beta"], beta)
			app.wantActive(t, "gamma", ids["gamma"], gamma)
		}
		step("leaves-beta", true, false, true, "galaxy", "gamma")
		step("leaves-primary", false, false, true, "gamma")
		// A late copy of an older event says nothing identity does not say now.
		step("late-event", false, false, true, "gamma")
		step("returns", true, true, true, "galaxy", "beta", "gamma")
		for tenant := range ids {
			if n := app.countAccounts(t, tenant, subject); n != 1 {
				t.Errorf("%s: %d accounts for one person", tenant, n)
			}
		}
	})

	t.Run("while identity does not answer nobody is closed or reopened", func(t *testing.T) {
		const subject, email = "28489fcc-d3f7-5c41-821c-8ae90ec0a17a", "silence@example.test"
		open := app.addAccount(t, "galaxy", subject, email)
		shut := app.addAccount(t, "beta", subject, email)
		if _, err := pgRepo.NewUserRepository(app.dbs["beta"]).CloseByIdentity(t.Context(), shut, subject); err != nil {
			t.Fatal(err)
		}
		app.identity.setDown(true)
		defer app.identity.setDown(false)
		if status, answer := app.deliver(t, "silence", subject, email, "active"); status < 500 {
			t.Errorf("answered %d %s, so the event is not sent again", status, answer)
		}
		app.wantActive(t, "galaxy", open, true)
		app.wantActive(t, "beta", shut, false)
	})

	t.Run("an account an admin closed stays closed", func(t *testing.T) {
		const subject, email = "a3980838-b97f-5c5a-81d2-ed4aa666534b", "admin-closed@example.test"
		id := app.addAccount(t, "beta", subject, email)
		// Closed once by identity and reopened, so an old reason is no help.
		repo := pgRepo.NewUserRepository(app.dbs["beta"])
		if _, err := repo.CloseByIdentity(t.Context(), id, subject); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.ReopenByIdentity(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		if err := repo.Delete(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		app.identity.activate(subject, "beta")
		if status, answer := app.deliver(t, "admin-closed", subject, email, "active"); status != http.StatusOK {
			t.Fatalf("%d %s", status, answer)
		}
		app.wantActive(t, "beta", id, false)
	})

	t.Run("the directory's door closes, lists and reopens", func(t *testing.T) {
		const subject = "fc0d3bfd-1962-5ed3-85d8-50d772a7d891"
		secret := http.Header{"X-Service-Secret": {"e2e-service-secret"}}
		id := app.addAccount(t, "beta", subject, "door@example.test")
		remove := "/internal/tenant-users?tenant=beta&reason=identity&id=" + id.String()

		app.identity.activate(subject, "beta")
		if status, answer, _ := app.send(t, http.MethodDelete, remove, secret, nil); status != http.StatusConflict || !strings.Contains(answer, "STILL_A_MEMBER") {
			t.Errorf("closing a member: %d %s", status, answer)
		}
		app.wantActive(t, "beta", id, true)
		app.identity.activate(subject, "home")
		if status, answer, _ := app.send(t, http.MethodDelete, remove, secret, nil); status != http.StatusOK {
			t.Errorf("closing someone who left: %d %s", status, answer)
		}
		app.wantActive(t, "beta", id, false)

		listed := func(query string) string {
			t.Helper()
			_, answer, _ := app.send(t, http.MethodGet, "/internal/tenant-users?tenant=beta&page_size=100"+query, secret, nil)
			var body struct {
				Data struct {
					Items []struct {
						ID     string `json:"id"`
						Reason string `json:"deactivation_reason"`
					} `json:"items"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(answer), &body); err != nil {
				t.Fatalf("%v: %s", err, answer)
			}
			for _, x := range body.Data.Items {
				if x.ID == id.String() {
					return x.Reason
				}
			}
			return "absent"
		}
		if got := listed(""); got != "absent" {
			t.Errorf("the plain list shows a closed account (%s)", got)
		}
		if got := listed("&include_deactivated=true"); got != userdom.DeactivatedByIdentity {
			t.Errorf("full list: reason %q", got)
		}

		app.identity.activate(subject, "beta")
		status, answer, _ := app.send(t, http.MethodPost, "/internal/tenant-users", secret,
			jsonBody(t, map[string]any{"tenant": "beta", "username": "another", "password": "password-1", "oidc_sub": subject}))
		if status != http.StatusOK || !strings.Contains(answer, id.String()) {
			t.Errorf("returning person: %d %s", status, answer)
		}
		app.wantActive(t, "beta", id, true)
		if n := app.countAccounts(t, "beta", subject); n != 1 {
			t.Errorf("%d accounts for one person", n)
		}
	})
}

// The statements themselves, against a real database.
func TestE2EClosingAndReopeningAccounts(t *testing.T) {
	env := newE2EEnv(t)
	ctx := context.Background()
	role, err := env.roleRepo.FindByName(ctx, userdom.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	add := func(username, subject, email string) *userdom.User {
		t.Helper()
		now := time.Now()
		u := &userdom.User{ID: uuid.New(), Username: username, PasswordHash: "x", FullName: username,
			RoleID: role.ID, OIDCSub: subject, Email: email, CreatedAt: now, UpdatedAt: now}
		if err := env.userRepo.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
		return u
	}

	t.Run("an edit in flight does not reopen an account", func(t *testing.T) {
		add("editor", "sub-editor", "")
		loaded, err := env.userRepo.FindByOIDCSub(ctx, "sub-editor")
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := env.userRepo.CloseByIdentity(ctx, loaded.ID, ""); err != nil || !changed {
			t.Fatalf("close: %v %v", changed, err)
		}
		loaded.FullName = "New Name"
		if err := env.userRepo.Update(ctx, loaded); err != nil {
			t.Fatal(err)
		}
		if _, err := env.userRepo.FindByID(ctx, loaded.ID); err == nil {
			t.Error("the edit reopened the account")
		}
	})

	t.Run("the latest decision about a person counts", func(t *testing.T) {
		first := add("twice", "sub-twice", "")
		if _, err := env.userRepo.CloseByIdentity(ctx, first.ID, ""); err != nil {
			t.Fatal(err)
		}
		second := add("twice", "sub-twice", "") // what the old sign-in used to create
		if err := env.userRepo.Delete(ctx, second.ID); err != nil {
			t.Fatal(err)
		}
		got, err := env.userRepo.FindByOIDCSubIncludingDeleted(ctx, "sub-twice")
		if err != nil || got.ID != second.ID || got.DeactivationReason != userdom.DeactivatedByAdmin {
			t.Errorf("got %+v (%v), want the account the admin closed", got, err)
		}
	})

	t.Run("an account matched by email is linked while it is closed", func(t *testing.T) {
		u := add("unlinked", "", "unlinked@example.test")
		if _, err := env.userRepo.CloseByIdentity(ctx, u.ID, "sub-unlinked"); err != nil {
			t.Fatal(err)
		}
		got, err := env.userRepo.FindByOIDCSubIncludingDeleted(ctx, "sub-unlinked")
		if err != nil || got.ID != u.ID {
			t.Errorf("not found again by its person: %v", err)
		}
	})

	t.Run("only identity's closures are reopened, an admin reopens any", func(t *testing.T) {
		u := add("by-admin", "sub-by-admin", "")
		if err := env.userRepo.Delete(ctx, u.ID); err != nil {
			t.Fatal(err)
		}
		if changed, err := env.userRepo.ReopenByIdentity(ctx, u.ID); err != nil || changed {
			t.Errorf("reopened an account an admin closed (%v)", err)
		}
		if err := env.userRepo.Reactivate(ctx, u.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := env.userRepo.FindByID(ctx, u.ID); err != nil {
			t.Errorf("after the admin reopened it: %v", err)
		}
	})

	t.Run("a username taken meanwhile is reported, not overwritten", func(t *testing.T) {
		u := add("popular", "sub-popular", "")
		if _, err := env.userRepo.CloseByIdentity(ctx, u.ID, ""); err != nil {
			t.Fatal(err)
		}
		add("popular", "sub-other", "")
		if _, err := env.userRepo.ReopenByIdentity(ctx, u.ID); err != userdom.ErrUsernameTaken { //nolint:errorlint // the exact sentinel is the contract
			t.Errorf("got %v", err)
		}
	})
}
