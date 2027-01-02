package e2e_test

// SPA-19168: an account linked to the Vortex sign-in has no password of its own.
// These tests start the real application and read the stored row back, so a link
// that forgets the password, or an edit that brings it back, would show.

import (
	"bytes"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/Paca-AI/api/internal/bootstrap"
	"github.com/Paca-AI/api/internal/config"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	pgRepo "github.com/Paca-AI/api/internal/repository/postgres"
	galaxyauthsvc "github.com/Paca-AI/api/internal/service/galaxyauth"
)

const localPassword = "password-1"

var requestID = regexp.MustCompile(`"request_id":"[^"]*"`)

// localAccount is an account of the primary tenant that is not linked and whose
// owner was told to change the password.
func (a *multiTenantApp) localAccount(t *testing.T, username, email string) uuid.UUID {
	t.Helper()
	id := a.addAccount(t, "galaxy", "", email)
	hash, err := bcrypt.GenerateFromPassword([]byte(localPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	a.exec(t, "galaxy", `UPDATE users SET username = $1, password_hash = $2, must_change_password = TRUE WHERE id = $3`,
		username, string(hash), id.String())
	return id
}

func (a *multiTenantApp) exec(t *testing.T, tenant, query string, args ...any) {
	t.Helper()
	if _, err := a.dbs[tenant].ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

type passwordRow struct {
	Hash       string `db:"password_hash"`
	MustChange bool   `db:"must_change_password"`
}

func (a *multiTenantApp) password(t *testing.T, id uuid.UUID) passwordRow {
	t.Helper()
	var row passwordRow
	if err := a.dbs["galaxy"].GetContext(t.Context(), &row,
		`SELECT password_hash, must_change_password FROM users WHERE id = $1`, id.String()); err != nil {
		t.Fatal(err)
	}
	return row
}

func (a *multiTenantApp) login(t *testing.T, username string) int {
	t.Helper()
	status, _ := a.loginAnswer(t, username, localPassword)
	return status
}

// loginAnswer leaves out the request id, the one thing that differs every time.
func (a *multiTenantApp) loginAnswer(t *testing.T, username, password string) (int, string) {
	t.Helper()
	status, answer, _ := a.send(t, http.MethodPost, "/api/v1/auth/login", http.Header{"Content-Type": {"application/json"}},
		jsonBody(t, map[string]any{"username": username, "password": password}))
	return status, requestID.ReplaceAllString(answer, "")
}

// directory writes an account the way the directory sync does.
func (a *multiTenantApp) directory(t *testing.T, method string, body map[string]any) {
	t.Helper()
	body["tenant"] = "galaxy"
	status, answer, _ := a.send(t, method, "/internal/tenant-users",
		http.Header{"X-Service-Secret": {"e2e-service-secret"}}, jsonBody(t, body))
	if status != http.StatusOK {
		t.Fatalf("%s: %d %s", method, status, answer)
	}
}

func TestE2ELinkedAccountsHaveNoPassword(t *testing.T) {
	app := startMultiTenantApp(t, withVortexSignIn, map[string]string{"AUTH_LOCAL_LOGIN_ENABLED": "true"})
	users := pgRepo.NewUserRepository(app.dbs["galaxy"])
	dropped := passwordRow{Hash: userdom.NoPassword}

	// Every way an account gets its link, on an account that could sign in with
	// its password a moment before.
	links := map[string]func(t *testing.T, id uuid.UUID, subject, email string){
		"directory sync": func(t *testing.T, id uuid.UUID, subject, _ string) {
			app.directory(t, http.MethodPatch, map[string]any{"id": id.String(), "oidc_sub": subject, "full_name": "Synced"})
		},
		"first sign-in": func(t *testing.T, id uuid.UUID, subject, email string) {
			svc := galaxyauthsvc.New(users, pgRepo.NewGlobalRoleRepository(app.dbs["galaxy"]), false, userdom.RoleUser, slog.New(slog.DiscardHandler))
			u, err := svc.ResolveOIDCUser(t.Context(), galaxyauthsvc.Identity{Subject: subject, Email: email})
			if err != nil || u.ID != id {
				t.Fatalf("signed in as %v (%v)", u, err)
			}
			if u.MustChangePassword {
				t.Error("the first session asks for a password change that is refused")
			}
		},
		"closed by email, then reopened": func(t *testing.T, id uuid.UUID, subject, email string) {
			if status, answer := app.deliver(t, "close-"+subject, subject, email, "suspended"); status != http.StatusOK {
				t.Fatalf("close: %d %s", status, answer)
			}
			app.wantActive(t, "galaxy", id, false)
			app.identity.activate(subject, "galaxy")
			if status, answer := app.deliver(t, "open-"+subject, subject, email, "active"); status != http.StatusOK {
				t.Fatalf("reopen: %d %s", status, answer)
			}
			app.wantActive(t, "galaxy", id, true)
		},
	}
	for name, link := range links {
		t.Run(name, func(t *testing.T) {
			subject := uuid.NewString()
			username := "local-" + subject[:8]
			email := username + "@example.test"
			id := app.localAccount(t, username, email)
			app.identity.activate(subject, "galaxy")
			if status := app.login(t, username); status != http.StatusOK {
				t.Fatalf("before the link: %d", status)
			}
			stale, err := users.FindByID(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}

			link(t, id, subject, email)
			if got := app.password(t, id); got != dropped {
				t.Errorf("stored after the link: %+v", got)
			}
			if status := app.login(t, username); status != http.StatusUnauthorized {
				t.Errorf("the old password answers %d", status)
			}

			stale.FullName = "Edited Meanwhile"
			if err := users.Update(t.Context(), stale); err != nil {
				t.Fatal(err)
			}
			if got := app.password(t, id); got != dropped {
				t.Errorf("an edit in flight brought back %+v", got)
			}
		})
	}

	t.Run("created linked", func(t *testing.T) {
		app.directory(t, http.MethodPost, map[string]any{"username": "born-linked", "password": localPassword, "oidc_sub": "sub-born-linked"})
		u, err := users.FindByOIDCSub(t.Context(), "sub-born-linked")
		if err != nil {
			t.Fatal(err)
		}
		if got := app.password(t, u.ID); got != dropped {
			t.Errorf("stored: %+v", got)
		}
	})

	t.Run("an email alone is no link", func(t *testing.T) {
		id := app.localAccount(t, "email-only", "")
		before := app.password(t, id)
		app.directory(t, http.MethodPatch, map[string]any{"id": id.String(), "email": "email-only@example.test"})
		if got := app.password(t, id); got != before {
			t.Errorf("the password changed: %+v", got)
		}
	})

	t.Run("a linked account is refused like a wrong password", func(t *testing.T) {
		app.localAccount(t, "not-linked", "")
		id := app.localAccount(t, "linked-with-hash", "")
		app.exec(t, "galaxy", `UPDATE users SET oidc_sub = 'sub-linked-with-hash' WHERE id = $1`, id.String())
		wantStatus, want := app.loginAnswer(t, "not-linked", "wrong-password")
		if wantStatus != http.StatusUnauthorized {
			t.Fatalf("wrong password: %d %s", wantStatus, want)
		}
		for name, username := range map[string]string{"linked": "linked-with-hash", "unknown": "nobody-by-this-name"} {
			if status, answer := app.loginAnswer(t, username, localPassword); status != wantStatus || answer != want {
				t.Errorf("%s: %d %s, want %d %s", name, status, answer, wantStatus, want)
			}
		}
	})

	t.Run("an account linked earlier keeps what is stored", func(t *testing.T) {
		const subject = "sub-linked-earlier"
		id := app.localAccount(t, "linked-earlier", "")
		app.exec(t, "galaxy", `UPDATE users SET oidc_sub = $1 WHERE id = $2`, subject, id.String())
		before := app.password(t, id)
		app.directory(t, http.MethodPatch, map[string]any{"id": id.String(), "oidc_sub": subject, "full_name": "Synced Again"})
		if got := app.password(t, id); got != before {
			t.Errorf("dropping old passwords is a separate step, yet: %+v", got)
		}
		u, err := users.FindByID(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if u.MustChangePassword {
			t.Error("asked to change a password that cannot be changed")
		}
	})
}

func TestE2EPasswordOfALinkedAccountCannotBeSet(t *testing.T) {
	env := newE2EEnv(t)
	adminClient, _ := apiKeyUserLogin(t, env, "pw-admin", "adminpass1")
	assignGlobalRolesByName(t, env, "pw-admin", "ADMIN")
	resp := login(env.ctx, t, adminClient, env.base, "pw-admin", "adminpass1")
	adminToken := cookieValue(resp, "access_token")
	_ = resp.Body.Close()
	seedUser(t, env, "pw-linked", localPassword, "Linked")
	u, err := env.userRepo.FindByUsername(env.ctx, "pw-linked")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.userRepo.SetOIDCIdentity(env.ctx, u.ID, "", "sub-pw-linked"); err != nil {
		t.Fatal(err)
	}
	ownToken := vortexSession(t, env.base, "", u.ID.String()).access

	for name, c := range map[string]struct {
		token, path string
		body        map[string]any
	}{
		"reset by an admin":   {adminToken, "/api/v1/admin/users/" + u.ID.String() + "/password", map[string]any{"new_password": "password-2"}},
		"changed by its user": {ownToken, "/api/v1/users/me/password", map[string]any{"current_password": localPassword, "new_password": "password-2"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := sendAdmin(t, env, http.Header{"Authorization": {"Bearer " + c.token}}, http.MethodPatch, c.path, c.body, http.StatusConflict)
			if got.ErrorCode != "USER_SIGNS_IN_WITH_VORTEX" {
				t.Errorf("error code %q", got.ErrorCode)
			}
		})
	}
}

func TestE2EAccountsCheck(t *testing.T) {
	app := startMultiTenantApp(t)
	now := time.Now()
	for i, c := range []struct {
		role, hash, subject string
		service, closed     bool
	}{
		{role: "USER", hash: "h", subject: "sub-1"},
		{role: "ADMIN", hash: "h", subject: "sub-2"},
		{role: "USER", hash: "h", subject: "sub-3", closed: true},
		{role: "USER", hash: userdom.NoPassword, subject: "sub-4"},
		{role: "ADMIN", hash: "h", service: true},
		{role: "ADMIN", hash: "h"},
		{role: "USER", hash: "h"},
		{role: "USER", hash: "h", closed: true},
	} {
		var deleted *time.Time
		if c.closed {
			deleted = &now
		}
		letter := string(rune('a' + i))
		app.exec(t, "beta", `
			INSERT INTO users (id, username, password_hash, full_name, role_id, oidc_sub, email, is_service, deleted_at)
			SELECT $1, $2, $3, 'Private Name', id, NULLIF($4, ''), $5, $6, $7 FROM global_roles WHERE name = $8`,
			uuid.NewString(), "private-user-"+letter, c.hash, c.subject, "private-"+letter+"@example.test", c.service, deleted, c.role)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := bootstrap.CheckAccounts(t.Context(), cfg, &out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	_, beta, _ := strings.Cut(report, `tenant "beta"`)
	beta, _, _ = strings.Cut(beta, "tenant ")
	// The seeded administrator and the agent bot are counted too.
	want := []string{
		"linked, password still stored open=2 closed=1",
		"linked, no password open=1 closed=0",
		"not linked, service, password open=1 closed=0",
		"not linked, administrator, password open=2 closed=0",
		"not linked, other, password open=1 closed=1",
		"not linked, no password open=1 closed=0",
		"all accounts open=8 closed=2",
	}
	var got []string
	for line := range strings.Lines(strings.TrimSpace(beta)) {
		got = append(got, strings.Join(strings.Fields(line), " "))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("beta:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n := strings.Count(report, "not linked, administrator, password   open=1 closed=0"); n != 2 {
		t.Errorf("the untouched tenants have one administrator each:\n%s", report)
	}
	for _, private := range []string{"private", "Private", "sub-", "@"} {
		if strings.Contains(report, private) {
			t.Errorf("the report contains %q:\n%s", private, report)
		}
	}
}
