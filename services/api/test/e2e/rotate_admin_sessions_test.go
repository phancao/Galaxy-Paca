package e2e_test

// SPA-19262: replacing the first administrator's password ends the sessions of
// that account, and of no other.

import (
	"bytes"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/Paca-AI/api/internal/bootstrap"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
)

func TestE2ERotationEndsTheSessionsOfThatAccount(t *testing.T) {
	app, cfg := prepareMultiTenantApp(t, map[string]string{"ADMIN_USERNAME": firstAdminName})
	const firstPassword = "made-at-creation"
	cfg.Admin.NewPassword = func() string { return firstPassword }
	app.run(t, cfg)

	accountID := func(tenant, where string) string {
		var id string
		if err := app.dbs[tenant].GetContext(t.Context(), &id, `SELECT id FROM users WHERE `+where+` LIMIT 1`); err != nil {
			t.Fatalf("%s: %v", tenant, err)
		}
		return id
	}
	minted := func(tenant, id string) string {
		token, err := jwttoken.New(e2eJWTSecret, e2eAccessTTL, e2eRefreshTTL).ForTenant(tenant).
			IssueAccess(id, "someone", "USER", uuid.NewString(), false)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	// The route the realtime service re-checks an open socket with.
	uses := func(token string) int {
		req := mustRequest(t.Context(), t, http.MethodGet, app.base+"/api/v1/users/me/global-permissions", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp := mustDo(t, &http.Client{}, req)
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}
	refreshes := func(token string) int {
		req := mustRequest(t.Context(), t, http.MethodPost, app.base+"/api/v1/auth/refresh", nil)
		req.AddCookie(&http.Cookie{Name: "refresh_token", Value: token})
		resp := mustDo(t, &http.Client{}, req)
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}
	signIn := func(password string) (access, refresh string) {
		resp := login(t.Context(), t, &http.Client{}, app.base, firstAdminName, password)
		defer func() { _ = resp.Body.Close() }()
		return cookieValue(resp, "access_token"), cookieValue(resp, "refresh_token")
	}
	rotate := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := bootstrap.RotateAdminCommand(t.Context(), cfg, args, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	byName := `username = '` + firstAdminName + `'`
	access, refresh := signIn(firstPassword)
	_, spare := signIn(firstPassword) // a refresh token is used once, so one more
	others := map[string]string{
		"another account": minted("galaxy", accountID("galaxy", `username <> '`+firstAdminName+`'`)),
		"another tenant":  minted("beta", accountID("beta", byName)),
	}
	want := func(when string, status int, tokens map[string]string) {
		t.Helper()
		for who, token := range tokens {
			if got := uses(token); got != status {
				t.Errorf("%s, %s: %d, want %d", when, who, got, status)
			}
		}
	}
	own := map[string]string{"the administrator": access}
	everyone := maps.Clone(others)
	maps.Copy(everyone, own)

	rotate()
	want("after the preview", http.StatusOK, everyone)
	if got := refreshes(spare); got != http.StatusOK {
		t.Errorf("after the preview the session refreshes with %d", got)
	}

	dir := t.TempDir()
	if out := rotate("--apply", "galaxy", dir); !strings.Contains(out, "sessions ended") {
		t.Errorf("the command does not say so:\n%s", out)
	}
	want("after the change", http.StatusUnauthorized, own)
	if got := refreshes(refresh); got != http.StatusUnauthorized {
		t.Errorf("the old session refreshes with %d", got)
	}
	want("after the change", http.StatusOK, others)

	// The ending must be remembered for as long as an old token could live.
	tc, _ := cfg.Tenant("galaxy")
	opts, err := redis.ParseURL(tc.RedisURL)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(opts)
	defer func() { _ = client.Close() }()
	key := "sessions:ended:" + accountID("galaxy", byName)
	if left := client.TTL(t.Context(), key).Val(); left < max(cfg.JWT.AccessTTL, cfg.JWT.RefreshTTL, cfg.JWT.RefreshSessionTTL) {
		t.Errorf("the ending is forgotten after %v", left)
	}

	// At once, without waiting.
	access, refresh = signIn(strings.TrimSpace(readPrivateFile(t, filepath.Join(dir, "galaxy.password"))))
	if use, again := uses(access), refreshes(refresh); use != http.StatusOK || again != http.StatusOK {
		t.Errorf("the new session: used %d, refreshed %d", use, again)
	}

	// Linked and without a password there is nothing to replace, and the
	// sessions end all the same: a run that failed half way can be repeated.
	app.exec(t, "galaxy", `UPDATE users SET oidc_sub = 'sub-admin', password_hash = $1 WHERE username = $2`, userdom.NoPassword, firstAdminName)
	if out := rotate("--apply", "galaxy", t.TempDir()); !strings.Contains(out, "new password=0 dropped=0") {
		t.Errorf("something was left to replace:\n%s", out)
	}
	want("after a repeated run", http.StatusUnauthorized, map[string]string{"the administrator": access})
	want("after a repeated run", http.StatusOK, others)

	// Without Redis the sessions could not be ended, so nothing is begun.
	cut := *cfg
	cut.Tenants = slices.Clone(cfg.Tenants)
	for i := range cut.Tenants {
		cut.Tenants[i].RedisURL = "redis://127.0.0.1:1/0"
	}
	before, noFiles := app.usersTable(t, "beta"), t.TempDir()
	if err := bootstrap.RotateAdminCommand(t.Context(), &cut, []string{"--apply", "beta", noFiles}, &bytes.Buffer{}); err == nil {
		t.Error("the password was replaced though the sessions could not be ended")
	}
	if files, err := os.ReadDir(noFiles); err != nil || len(files) != 0 || app.usersTable(t, "beta") != before {
		t.Errorf("something changed without Redis (%d files, %v)", len(files), err)
	}
}
