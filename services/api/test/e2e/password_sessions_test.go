package e2e_test

// SPA-19262: a session begun with a password ends when that password is replaced
// or dropped, whichever way. Every other session goes on.

import (
	"bytes"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Paca-AI/api/internal/bootstrap"
	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
)

// session is an open session: an access token to use and one refresh.
type session struct{ base, access, refresh string }

func passwordSession(t *testing.T, base, username, password string) session {
	t.Helper()
	resp := login(t.Context(), t, &http.Client{}, base, username, password)
	defer func() { _ = resp.Body.Close() }()
	return session{base, cookieValue(resp, "access_token"), cookieValue(resp, "refresh_token")}
}

func vortexSession(t *testing.T, base, tenant, userID string) session {
	t.Helper()
	tm := jwttoken.New(e2eJWTSecret, e2eAccessTTL, e2eRefreshTTL).ForTenant(tenant)
	origin := domainauth.SessionOrigin{SignedInAt: time.Now(), WithVortex: true}
	family := uuid.NewString()
	access, err := tm.IssueAccessSince(origin, userID, "someone", "USER", family, false)
	if err != nil {
		t.Fatal(err)
	}
	refresh, err := tm.IssueRefreshSince(origin, userID, "someone", "USER", family, true, e2eRefreshTTL)
	if err != nil {
		t.Fatal(err)
	}
	return session{base, access, refresh}
}

// want uses the session and then refreshes it, which can be done once. The route
// is the one the realtime service re-checks an open socket with.
func (s session) want(t *testing.T, which string, open bool) {
	t.Helper()
	status := http.StatusUnauthorized
	if open {
		status = http.StatusOK
	}
	use := mustRequest(t.Context(), t, http.MethodGet, s.base+"/api/v1/users/me/global-permissions", nil)
	use.Header.Set("Authorization", "Bearer "+s.access)
	renew := mustRequest(t.Context(), t, http.MethodPost, s.base+"/api/v1/auth/refresh", nil)
	renew.AddCookie(&http.Cookie{Name: "refresh_token", Value: s.refresh})
	for what, req := range map[string]*http.Request{"used": use, "refreshed": renew} {
		resp := mustDo(t, &http.Client{}, req)
		_ = resp.Body.Close()
		if resp.StatusCode != status {
			t.Errorf("%s, %s: %d, want %d", which, what, resp.StatusCode, status)
		}
	}
}

func TestE2EAPasswordsSessionsEndWithIt(t *testing.T) {
	env := newE2EEnv(t)
	const password, next = "password-1", "password-2"
	seedUser(t, env, "sessions-admin", password, "Admin")
	assignGlobalRolesByName(t, env, "sessions-admin", "ADMIN")
	admin := http.Header{"Authorization": {"Bearer " + passwordSession(t, env.base, "sessions-admin", password).access}}

	for name, change := range map[string]func(t *testing.T, id uuid.UUID, own session){
		"reset by an administrator": func(t *testing.T, id uuid.UUID, _ session) {
			patchPassword(t, env, admin, "/api/v1/admin/users/"+id.String()+"/password", map[string]any{"new_password": next})
		},
		"changed by its owner": func(t *testing.T, _ uuid.UUID, own session) {
			patchPassword(t, env, http.Header{"Authorization": {"Bearer " + own.access}}, "/api/v1/users/me/password",
				map[string]any{"current_password": password, "new_password": next})
		},
		"dropped by the link": func(t *testing.T, id uuid.UUID, _ session) {
			if err := env.userRepo.SetOIDCIdentity(env.ctx, id, "", "sub-"+id.String()); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			username := "sessions-" + uuid.NewString()[:8]
			seedUser(t, env, username, password, "Person")
			seedUser(t, env, username+"-other", password, "Other")
			u, err := env.userRepo.FindByUsername(env.ctx, username)
			if err != nil {
				t.Fatal(err)
			}
			own, elsewhere := passwordSession(t, env.base, username, password), passwordSession(t, env.base, username, password)
			other := passwordSession(t, env.base, username+"-other", password)
			vortex := vortexSession(t, env.base, "", u.ID.String())

			// Another edit of the account is no change of its password.
			u.FullName = "Renamed"
			if err := env.userRepo.Update(env.ctx, u); err != nil {
				t.Fatal(err)
			}
			passwordSession(t, env.base, username, password).want(t, "before the change", true)

			change(t, u.ID, own)
			own.want(t, "the session of the change", false)
			elsewhere.want(t, "a session elsewhere", false)
			other.want(t, "another account", true)
			vortex.want(t, "a Vortex session", true)
		})
	}
}

func patchPassword(t *testing.T, env *e2eEnv, cred http.Header, path string, body map[string]any) {
	t.Helper()
	req := mustRequest(t.Context(), t, http.MethodPatch, env.base+path, jsonBody(t, body))
	req.Header = cred.Clone()
	req.Header.Set("Content-Type", "application/json")
	resp := mustDo(t, &http.Client{}, req)
	defer func() { _ = resp.Body.Close() }()
	assertStatus(t, resp, http.StatusNoContent)
}

func TestE2ERotationEndsTheSessionsOfThatAccount(t *testing.T) {
	const first = "configured-password"
	app, cfg := prepareMultiTenantApp(t, map[string]string{"ADMIN_USERNAME": firstAdminName, "ADMIN_PASSWORD": first})
	app.run(t, cfg)

	// Without the Vortex sign-in the configured password is the primary's alone.
	if opens(app.firstAdminPassword(t, "beta"), first) {
		t.Error("beta is opened by the configured password")
	}
	adminOf := func(tenant string) (id string) {
		if err := app.dbs[tenant].GetContext(t.Context(), &id, `SELECT id FROM users WHERE username = $1`, firstAdminName); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := adminOf("galaxy")
	rotate := func(args ...string) {
		t.Helper()
		if err := bootstrap.RotateAdminCommand(t.Context(), cfg, args, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
	}
	begin := func(password string) session { return passwordSession(t, app.base, firstAdminName, password) }
	// Not marked as Vortex's: the same administrator of another tenant.
	beta := func() session {
		tm := jwttoken.New(e2eJWTSecret, e2eAccessTTL, e2eRefreshTTL).ForTenant("beta")
		access, errA := tm.IssueAccess(adminOf("beta"), firstAdminName, "ADMIN", "fam-beta", false)
		refresh, errR := tm.IssueRefresh(adminOf("beta"), firstAdminName, "ADMIN", "fam-beta")
		if errA != nil || errR != nil {
			t.Fatal(errA, errR)
		}
		return session{app.base, access, refresh}
	}()

	previewed, old, older := begin(first), begin(first), begin(first)
	rotate()
	previewed.want(t, "after the preview", true)

	dir := t.TempDir()
	rotate("--apply", "galaxy", dir)
	old.want(t, "begun before the change", false)
	beta.want(t, "another tenant", true)
	second := strings.TrimSpace(readPrivateFile(t, filepath.Join(dir, "galaxy.password")))
	begin(second).want(t, "begun after the change", true)

	// Putting the password back opens the account with it, and no old session.
	late := begin(second)
	app.undoRotation(t, cfg, "galaxy", dir)
	older.want(t, "begun before the change, now undone", false)
	late.want(t, "begun before the undo", false)
	again := begin(first)

	// Linked, with a password still stored: it is dropped.
	app.exec(t, "galaxy", `UPDATE users SET oidc_sub = 'sub-admin' WHERE id = $1`, id)
	vortex := vortexSession(t, app.base, "galaxy", id)
	rotate("--apply", "galaxy", t.TempDir())
	again.want(t, "the dropped password", false)
	vortex.want(t, "the Vortex session", true)
}
