package e2e_test

// SPA-18928: on a deployment where people sign in through Vortex, users.email
// and users.oidc_sub come only from the directory sync and from the identity a
// person signs in with. Nobody writes them by hand, an admin included. These
// tests drive the real router against real Postgres and read the stored row
// back, so a refusal that still wrote something would show.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
	galaxyauthsvc "github.com/Paca-AI/api/internal/service/galaxyauth"
	"github.com/Paca-AI/api/internal/service/nexussync"
)

const identityManagedCode = "USER_IDENTITY_MANAGED_BY_DIRECTORY"

// identityRow is what the database holds, read without going through the
// service under test.
type identityRow struct {
	FullName string `db:"full_name"`
	Role     string `db:"role"`
	Email    string `db:"email"`
	OIDCSub  string `db:"oidc_sub"`
}

func readIdentityRow(t *testing.T, env *e2eEnv, id uuid.UUID) identityRow {
	t.Helper()
	var row identityRow
	if err := env.db.GetContext(env.ctx, &row, `
		SELECT u.full_name, r.name AS role,
		       COALESCE(u.email, '') AS email, COALESCE(u.oidc_sub, '') AS oidc_sub
		FROM users u JOIN global_roles r ON r.id = u.role_id
		WHERE u.id = $1`, id.String()); err != nil {
		t.Fatalf("read user row: %v", err)
	}
	return row
}

// syncedUser creates an account the way the directory sync does.
func syncedUser(t *testing.T, env *e2eEnv, username, email, sub string) uuid.UUID {
	t.Helper()
	u, err := env.userService.Create(env.ctx, userdom.CreateInput{
		Username: username, Password: "throwaway-1", FullName: "Synced Person",
		Email: email, OIDCSub: sub, FromDirectory: true,
	})
	if err != nil {
		t.Fatalf("directory sync create: %v", err)
	}
	return u.ID
}

// identityServer stands in for the Vortex identity service and points the
// client at it; the webhook asks it before restoring an account.
func identityServer(t *testing.T, users ...*vortexidentity.User) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(users)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GALAXY_IDENTITY_URL", srv.URL)
	t.Setenv("GALAXY_INTERNAL_SERVICE_SECRET", "e2e-identity-secret")
}

// adminCredentials returns the ways an admin can present themselves to the
// admin API: a session, and an API key (what the MCP server uses too).
func adminCredentials(t *testing.T, env *e2eEnv, username string) map[string]http.Header {
	t.Helper()
	client, _ := apiKeyUserLogin(t, env, username, "adminpass1")
	assignGlobalRolesByName(t, env, username, "ADMIN")
	resp := login(env.ctx, t, client, env.base, username, "adminpass1")
	defer func() { _ = resp.Body.Close() }()
	token := cookieValue(resp, "access_token")
	_, rawKey := createAPIKey(t, env, client, token, "admin-key")
	return map[string]http.Header{
		"session": {"Authorization": {"Bearer " + token}},
		"api_key": {"X-Api-Key": {rawKey}},
	}
}

func sendAdmin(t *testing.T, env *e2eEnv, cred http.Header, method, path string, body map[string]any) *http.Response {
	t.Helper()
	req := mustRequest(env.ctx, t, method, env.base+path, jsonBody(t, body))
	for k, v := range cred {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	resp := mustDo(t, &http.Client{}, req)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestE2E_IdentityFieldsAreRefusedFromAdmins(t *testing.T) {
	env := newE2EEnvWithIdentityOwner(t, true)
	creds := adminCredentials(t, env, "identity-admin")
	target := syncedUser(t, env, "synced.person", "person@vortex.test", "sub-person")
	before := readIdentityRow(t, env, target)

	updates := map[string]map[string]any{
		"email":                  {"email": "other@vortex.test"},
		"oidc_sub":               {"oidc_sub": "sub-other"},
		"both":                   {"email": "other@vortex.test", "oidc_sub": "sub-other"},
		"same value":             {"email": "person@vortex.test"},
		"empty value":            {"email": ""},
		"together with others":   {"full_name": "Renamed", "role": "ADMIN", "email": "other@vortex.test"},
		"different letter cases": {"Email": "other@vortex.test"},
	}
	for credName, cred := range creds {
		for name, body := range updates {
			t.Run(credName+"/update/"+name, func(t *testing.T) {
				resp := sendAdmin(t, env, cred, http.MethodPatch, "/api/v1/admin/users/"+target.String(), body)
				if resp.StatusCode != http.StatusForbidden {
					t.Errorf("expected HTTP 403, got %d", resp.StatusCode)
				} else {
					assertErrorCode(t, resp, identityManagedCode)
				}
				if got := readIdentityRow(t, env, target); got != before {
					t.Errorf("a refused request changed the row: before %+v, after %+v", before, got)
				}
			})
		}
		for name, extra := range map[string]map[string]any{
			"email":    {"email": "new@vortex.test"},
			"oidc_sub": {"oidc_sub": "sub-new"},
		} {
			t.Run(credName+"/create/"+name, func(t *testing.T) {
				username := "by-hand-" + credName + "-" + name
				body := map[string]any{"username": username, "password": "password-1", "full_name": "By Hand"}
				for k, v := range extra {
					body[k] = v
				}
				resp := sendAdmin(t, env, cred, http.MethodPost, "/api/v1/admin/users", body)
				if resp.StatusCode != http.StatusForbidden {
					t.Errorf("expected HTTP 403, got %d", resp.StatusCode)
				} else {
					assertErrorCode(t, resp, identityManagedCode)
				}
				var rows int
				if err := env.db.GetContext(env.ctx, &rows, `SELECT count(*) FROM users WHERE username = $1`, username); err != nil {
					t.Fatalf("count: %v", err)
				}
				if rows != 0 {
					t.Errorf("a refused create left %d row(s)", rows)
				}
			})
		}
	}
}

func TestE2E_AdminsKeepTheOtherFields(t *testing.T) {
	env := newE2EEnvWithIdentityOwner(t, true)
	cred := adminCredentials(t, env, "other-fields-admin")["session"]
	target := syncedUser(t, env, "synced.person", "person@vortex.test", "sub-person")

	resp := sendAdmin(t, env, cred, http.MethodPatch, "/api/v1/admin/users/"+target.String(),
		map[string]any{"full_name": "Renamed", "role": "ADMIN"})
	assertStatus(t, resp, http.StatusOK)
	want := identityRow{FullName: "Renamed", Role: "ADMIN", Email: "person@vortex.test", OIDCSub: "sub-person"}
	if got := readIdentityRow(t, env, target); got != want {
		t.Fatalf("want %+v, got %+v", want, got)
	}

	resp = sendAdmin(t, env, cred, http.MethodPost, "/api/v1/admin/users",
		map[string]any{"username": "local-only", "password": "password-1", "full_name": "Local Only"})
	assertStatus(t, resp, http.StatusCreated)
}

func TestE2E_WithoutVortexAdminsStillSetIdentity(t *testing.T) {
	env := newE2EEnv(t)
	cred := adminCredentials(t, env, "standalone-admin")["api_key"]

	resp := sendAdmin(t, env, cred, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"username": "standalone", "password": "password-1", "full_name": "Standalone",
		"email": "first@local.test", "oidc_sub": "sub-first",
	})
	assertStatus(t, resp, http.StatusCreated)
	var created envelope
	decodeJSON(t, resp, &created)
	id := uuid.MustParse(assertDataMap(t, created)["id"].(string))

	resp = sendAdmin(t, env, cred, http.MethodPatch, "/api/v1/admin/users/"+id.String(),
		map[string]any{"email": "second@local.test", "oidc_sub": "sub-second"})
	assertStatus(t, resp, http.StatusOK)
	if got := readIdentityRow(t, env, id); got.Email != "second@local.test" || got.OIDCSub != "sub-second" {
		t.Fatalf("identity not updated: %+v", got)
	}

	// An empty value keeps meaning "leave unchanged" here.
	resp = sendAdmin(t, env, cred, http.MethodPatch, "/api/v1/admin/users/"+id.String(), map[string]any{"email": ""})
	assertStatus(t, resp, http.StatusOK)
	if got := readIdentityRow(t, env, id); got.Email != "second@local.test" {
		t.Fatalf("an empty email must not clear the stored one: %+v", got)
	}
}

// The writers that carry what Identity says keep working with the rule on.
func TestE2E_IdentityStillArrivesFromVortex(t *testing.T) {
	env := newE2EEnvWithIdentityOwner(t, true)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("directory sync creates, links and corrects", func(t *testing.T) {
		id := syncedUser(t, env, "sync.person", "before@vortex.test", "")
		email, sub := "after@vortex.test", "sub-sync"
		if _, err := env.userService.AdminUpdate(env.ctx, id, userdom.AdminUpdateInput{
			Email: &email, OIDCSub: &sub, FromDirectory: true,
		}); err != nil {
			t.Fatalf("directory sync update: %v", err)
		}
		if got := readIdentityRow(t, env, id); got.Email != email || got.OIDCSub != sub {
			t.Fatalf("sync did not write the identity: %+v", got)
		}
	})

	login := galaxyauthsvc.New(env.userRepo, env.roleRepo, true, userdom.RoleUser, log)

	t.Run("first sign-in links the account holding the email", func(t *testing.T) {
		id := syncedUser(t, env, "first.login", "first@vortex.test", "")
		if _, err := login.ResolveOIDCUser(env.ctx, galaxyauthsvc.Identity{Subject: "sub-first", Email: "first@vortex.test"}); err != nil {
			t.Fatalf("sign-in: %v", err)
		}
		if got := readIdentityRow(t, env, id); got.OIDCSub != "sub-first" {
			t.Fatalf("sign-in did not link: %+v", got)
		}
	})

	t.Run("first sign-in creates a missing account", func(t *testing.T) {
		u, err := login.ResolveOIDCUser(env.ctx, galaxyauthsvc.Identity{Subject: "sub-new", Email: "new@vortex.test"})
		if err != nil {
			t.Fatalf("sign-in: %v", err)
		}
		if got := readIdentityRow(t, env, u.ID); got.OIDCSub != "sub-new" || got.Email != "new@vortex.test" {
			t.Fatalf("sign-in did not store the identity: %+v", got)
		}
	})

	t.Run("delegated first call creates a missing account", func(t *testing.T) {
		u, err := login.ProvisionDelegatedUser(env.ctx, galaxyauthsvc.Identity{Subject: "sub-delegated", Email: "delegated@vortex.test"})
		if err != nil {
			t.Fatalf("delegated call: %v", err)
		}
		if got := readIdentityRow(t, env, u.ID); got.OIDCSub != "sub-delegated" || got.Email != "delegated@vortex.test" {
			t.Fatalf("delegated call did not store the identity: %+v", got)
		}
	})

	t.Run("identity webhook deactivates and restores", func(t *testing.T) {
		id := syncedUser(t, env, "webhook.person", "webhook@vortex.test", "sub-webhook")
		identityServer(t, &vortexidentity.User{ID: "sub-webhook", Email: "webhook@vortex.test", Status: "active"})
		sync := nexussync.New(env.userRepo, log)
		for _, step := range []struct {
			status string
			want   nexussync.Outcome
		}{
			{"disabled", nexussync.OutcomeDeprovisioned},
			{"active", nexussync.OutcomeRestored},
		} {
			got, err := sync.ApplyUserChanged(context.Background(), nexussync.UserChanged{UserID: "sub-webhook", Status: step.status})
			if err != nil || got != step.want {
				t.Fatalf("status %q: want %q, got %q (%v)", step.status, step.want, got, err)
			}
		}
		if got := readIdentityRow(t, env, id); got.Email != "webhook@vortex.test" || got.OIDCSub != "sub-webhook" {
			t.Fatalf("the identity changed across deactivate and restore: %+v", got)
		}
	})
}
