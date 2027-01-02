package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Paca-AI/api/internal/bootstrap"
	"github.com/Paca-AI/api/internal/config"
)

// SPA-18928: the other tests build the user service by hand, so they stay
// green if bootstrap stops passing the switch. This one starts the whole
// application from its environment, the way a deployment does.
func TestE2E_IdentityRuleFollowsTheDeploymentConfig(t *testing.T) {
	// Which settings turn the rule on is config's own test; one is enough here,
	// because stopping a whole application takes seconds.
	signsInWithVortex := map[string]string{
		"OIDC_ISSUER":              "https://portal.example.test",
		"OIDC_CLIENT_ID":           "paca",
		"OIDC_CLIENT_SECRET":       "e2e-client-secret",
		"OIDC_REDIRECT_URL":        "https://paca.example.test/callback",
		"OIDC_TENANT":              "boot",
		"AUTH_LOCAL_LOGIN_ENABLED": "true", // the way in for this test's admin

		"GALAXY_INTERNAL_SERVICE_SECRET": "e2e-service-secret",
	}
	for _, c := range []struct {
		name    string
		env     map[string]string
		managed bool
	}{
		{"no Vortex", nil, false},
		{"signs in with Vortex", signsInWithVortex, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := bootApplication(t, c.env)

			cfg := sendAdmin(t, env, nil, http.MethodGet, "/api/v1/auth/config", nil, http.StatusOK)
			if got := assertDataMap(t, cfg)["identity_managed_by_directory"]; got != c.managed {
				t.Errorf("auth config advertises %v, want %v", got, c.managed)
			}

			resp := login(env.ctx, t, &http.Client{}, env.base, "boot-admin", "adminpass1")
			defer func() { _ = resp.Body.Close() }()
			cred := http.Header{"Authorization": {"Bearer " + cookieValue(resp, "access_token")}}

			wantStatus, wantCode := http.StatusCreated, ""
			if c.managed {
				wantStatus, wantCode = http.StatusForbidden, identityManagedCode
			}
			got := sendAdmin(t, env, cred, http.MethodPost, "/api/v1/admin/users", map[string]any{
				"username": "by-hand", "password": "password-1", "full_name": "By Hand", "email": "by-hand@local.test",
			}, wantStatus)
			if got.ErrorCode != wantCode {
				t.Errorf("error_code = %q, want %q", got.ErrorCode, wantCode)
			}
		})
	}
}

// bootApplication runs the real application on a fresh database and returns
// where to reach it.
func bootApplication(t *testing.T, extra map[string]string) *e2eEnv {
	t.Helper()
	outer := newE2EEnv(t) // skips without Docker; its connection creates the database
	name := fmt.Sprintf("boot_%04d", testDBSeq.Add(1))
	if _, err := outer.db.ExecContext(outer.ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = outer.db.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
	})

	listener, err := (&net.ListenConfig{}).Listen(outer.ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	address := listener.Addr().String()
	_ = listener.Close()

	// Startup only checks that its bucket exists. A stub says yes, so this test
	// does not depend on the optional MinIO container.
	storage := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(storage.Close)

	settings := map[string]string{
		"STORAGE_ENDPOINT":          strings.TrimPrefix(storage.URL, "http://"),
		"PORT":                      address[strings.LastIndex(address, ":")+1:],
		"DATABASE_URL":              strings.Replace(sharedPGDSN, "/testdb?", "/"+name+"?", 1),
		"REDIS_URL":                 strings.TrimSuffix(sharedRedisURL, "/0") + "/9",
		"JWT_SECRET":                e2eJWTSecret,
		"ADMIN_USERNAME":            "boot-admin",
		"ADMIN_PASSWORD":            "adminpass1",
		"STORAGE_ACCESS_KEY_ID":     "minioadmin",
		"STORAGE_SECRET_ACCESS_KEY": "minioadmin",
		"PLUGINS_WASM_DIR":          t.TempDir(),
	}
	for k, v := range extra {
		settings[k] = v
	}
	for k, v := range settings {
		t.Setenv(k, v)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	// What a named tenant's admin gets instead of ADMIN_PASSWORD (SPA-19262).
	cfg.Admin.NewPassword = func() string { return cfg.Admin.Password }
	app, err := bootstrap.New(cfg)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- app.Run() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = app.Shutdown(ctx)
		if err := <-stopped; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("server: %v", err)
		}
	})

	for range 100 {
		conn, err := (&net.Dialer{}).DialContext(outer.ctx, "tcp", address)
		if err == nil {
			_ = conn.Close()
			return &e2eEnv{ctx: outer.ctx, base: "http://" + address}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the application did not start listening")
	return nil
}
