package e2e_test

// SPA-19262: the first administrator of every tenant has a password of that
// tenant's own. Two hashes of one password differ, so these tests record the
// passwords that are made and compare each with the stored hashes.

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/Paca-AI/api/internal/bootstrap"
	"github.com/Paca-AI/api/internal/config"
	userdom "github.com/Paca-AI/api/internal/domain/user"
)

const (
	firstAdminName     = "first-admin-name"
	configuredPassword = "configured-password"
)

// usersTable is every column of every account, so that any write shows.
func (a *multiTenantApp) usersTable(t *testing.T, tenant string) string {
	t.Helper()
	var rows string
	if err := a.dbs[tenant].GetContext(t.Context(), &rows,
		`SELECT string_agg(u::text, E'\n' ORDER BY id) FROM users u`); err != nil {
		t.Fatalf("%s: %v", tenant, err)
	}
	return rows
}

func (a *multiTenantApp) firstAdminPassword(t *testing.T, tenant string) passwordRow {
	t.Helper()
	var row passwordRow
	if err := a.dbs[tenant].GetContext(t.Context(), &row,
		`SELECT password_hash, must_change_password FROM users WHERE username = $1`, firstAdminName); err != nil {
		t.Fatalf("%s: %v", tenant, err)
	}
	return row
}

func opens(row passwordRow, password string) bool {
	return bcrypt.CompareHashAndPassword([]byte(row.Hash), []byte(password)) == nil
}

// bootQuietly starts the application without serving, and returns what it logged.
func bootQuietly(t *testing.T, cfg *config.Config) string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	stdout := os.Stdout
	os.Stdout = f
	_, err = bootstrap.New(cfg)
	os.Stdout = stdout
	if err != nil {
		t.Fatalf("start the application: %v", err)
	}
	logged, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(logged)
}

// readPrivateFile also checks that only the owner can read the file.
func readPrivateFile(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("%s has mode %v", filepath.Base(path), info.Mode())
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestE2EFirstAdministratorPasswords(t *testing.T) {
	app, cfg := prepareMultiTenantApp(t, withVortexSignIn, map[string]string{"ADMIN_USERNAME": firstAdminName, "ADMIN_PASSWORD": configuredPassword})
	var made []string
	cfg.Admin.NewPassword = func() string {
		made = append(made, rand.Text())
		return made[len(made)-1]
	}
	wantNoPassword := func(t *testing.T, what, text string) {
		t.Helper()
		for _, private := range append([]string{configuredPassword, "$2a$"}, made...) {
			if strings.Contains(text, private) {
				t.Errorf("%s shows a password or its hash:\n%s", what, text)
			}
		}
	}
	tenants := []string{"galaxy", "beta", "gamma"}

	logged := bootQuietly(t, cfg)
	if !strings.Contains(logged, "admin account created") {
		t.Fatalf("the log was not captured:\n%s", logged)
	}
	wantNoPassword(t, "the log", logged)

	// Each tenant has its own, the primary too; the configured one opens none.
	if len(made) != 3 || made[0] == made[1] || made[0] == made[2] || made[1] == made[2] {
		t.Fatalf("%d passwords were made, want one for each of three new tenants", len(made))
	}
	for i, tenant := range tenants {
		own, row := made[i], app.firstAdminPassword(t, tenant)
		for _, password := range append([]string{configuredPassword}, made...) {
			if opens(row, password) != (password == own) {
				t.Errorf("%s: opened by another tenant's password, or not by its own", tenant)
			}
		}
	}

	t.Run("a restart changes no password", func(t *testing.T) {
		before := map[string]passwordRow{}
		for _, tenant := range tenants {
			before[tenant] = app.firstAdminPassword(t, tenant)
		}
		restarted := *cfg
		restarted.Admin.Password = "configured-later"
		bootQuietly(t, &restarted)
		for _, tenant := range tenants {
			if app.firstAdminPassword(t, tenant) != before[tenant] {
				t.Errorf("%s: the password changed", tenant)
			}
		}
	})

	// Only the command replaces a password, also one that equals the setting.
	old, err := bcrypt.GenerateFromPassword([]byte(configuredPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	app.exec(t, "galaxy", `UPDATE users SET password_hash = $1 WHERE username = $2`, string(old), firstAdminName)
	t.Run("a restart leaves a password that equals the setting", func(t *testing.T) {
		count := len(made)
		bootQuietly(t, cfg)
		if len(made) != count || !opens(app.firstAdminPassword(t, "galaxy"), configuredPassword) {
			t.Error("the start replaced a password that was there")
		}
	})

	t.Run("the preview only counts", func(t *testing.T) {
		// Two of beta's administrator's keys are active, and one of another account.
		app.exec(t, "beta", `
			INSERT INTO api_keys (user_id, name, key_prefix, key_hash, expires_at, revoked_at)
			SELECT u.id, 'key', 'prefix', gen_random_uuid()::text, k.expires_at, k.revoked_at
			FROM users u, (VALUES
				(true, NULL::timestamptz, NULL::timestamptz),
				(true, now() + interval '1 hour', NULL),
				(true, now() - interval '1 hour', NULL),
				(true, NULL, now()),
				(false, NULL, NULL)) AS k(own, expires_at, revoked_at)
			WHERE (u.username = $1) = k.own`, firstAdminName)
		before := map[string]string{}
		for _, tenant := range tenants {
			before[tenant] = app.usersTable(t, tenant)
		}
		var out bytes.Buffer
		if err := bootstrap.RotateAdminCommand(t.Context(), cfg, nil, &out); err != nil {
			t.Fatal(err)
		}
		for _, tenant := range tenants {
			if app.usersTable(t, tenant) != before[tenant] {
				t.Errorf("%s: the preview wrote to the accounts", tenant)
			}
		}
		wantNoPassword(t, "the preview", out.String())
		if strings.Contains(out.String(), firstAdminName) {
			t.Errorf("the preview names the account:\n%s", out.String())
		}
		for line, want := range map[string]int{
			"not linked, gets a new password 1":    3,
			"linked, stored password is dropped 0": 3,
			"password is ADMIN_PASSWORD 1":         1,

			"active API keys, ask first if any 2": 1,
			"active API keys, ask first if any 0": 2,
		} {
			n := 0
			for got := range strings.Lines(out.String()) {
				if strings.Join(strings.Fields(got), " ") == line {
					n++
				}
			}
			if n != want {
				t.Errorf("%q is there %d times, want %d:\n%s", line, n, want, out.String())
			}
		}

		// Nor does a failure name it.
		renamed := *cfg
		renamed.Admin.Username = "no-such-administrator"
		out.Reset()
		err := bootstrap.RotateAdminCommand(t.Context(), &renamed, nil, &out)
		if err == nil || strings.Contains(err.Error()+out.String(), renamed.Admin.Username) {
			t.Errorf("preview without an administrator: %v\n%s", err, out.String())
		}
	})

	t.Run("one tenant is changed and can be put back", func(t *testing.T) {
		dir := t.TempDir()
		before := app.firstAdminPassword(t, "beta")
		others := app.usersTable(t, "galaxy") + app.usersTable(t, "gamma")
		var out bytes.Buffer
		if err := bootstrap.RotateAdminCommand(t.Context(), cfg, []string{"--apply", "beta", dir}, &out); err != nil {
			t.Fatal(err)
		}
		wantNoPassword(t, "the output", out.String())
		if strings.Contains(out.String(), firstAdminName) {
			t.Errorf("the output names the account: %s", out.String())
		}
		if !strings.Contains(out.String(), "2 API keys of the account are still active") {
			t.Errorf("the output does not say which API keys are left:\n%s", out.String())
		}
		password := strings.TrimSpace(readPrivateFile(t, filepath.Join(dir, "beta.password")))
		after := app.firstAdminPassword(t, "beta")
		if password != made[len(made)-1] || !opens(after, password) || opens(after, made[1]) {
			t.Error("the stored password is not the new one in the file")
		}
		if app.usersTable(t, "galaxy")+app.usersTable(t, "gamma") != others {
			t.Error("another tenant changed")
		}

		// A second run would overwrite the undo of the first.
		if err := bootstrap.RotateAdminCommand(t.Context(), cfg, []string{"--apply", "beta", dir}, &out); err == nil {
			t.Error("a second run into the same directory went through")
		}
		if app.firstAdminPassword(t, "beta") != after {
			t.Error("the refused run changed the password")
		}

		app.undoRotation(t, cfg, "beta", dir)
		if got := app.firstAdminPassword(t, "beta"); got != before {
			t.Errorf("put back %+v, want what was there", got)
		}
	})

	t.Run("no change without both files", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "gamma.password"), []byte("earlier"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := app.usersTable(t, "gamma")
		if err := bootstrap.RotateAdminCommand(t.Context(), cfg, []string{"--apply", "gamma", dir}, &bytes.Buffer{}); err == nil {
			t.Error("the password changed though it could not be written down")
		}
		if app.usersTable(t, "gamma") != before {
			t.Error("the account changed")
		}
		if _, err := os.Stat(filepath.Join(dir, "gamma.undo.sql")); !os.IsNotExist(err) {
			t.Errorf("the undo of a change that did not happen is left: %v", err)
		}
	})

	t.Run("an incomplete command changes nothing", func(t *testing.T) {
		dir := t.TempDir()
		before := app.usersTable(t, "beta")
		for _, args := range [][]string{{"--apply"}, {"--apply", "beta"}, {"beta", dir}, {"--preview", "beta", dir}, {"--apply", "beta", dir, "gamma"}} {
			if err := bootstrap.RotateAdminCommand(t.Context(), cfg, args, &bytes.Buffer{}); err == nil {
				t.Errorf("%q was accepted", args)
			}
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 || app.usersTable(t, "beta") != before {
			t.Errorf("something was written (%d files, %v)", len(files), err)
		}
	})

	t.Run("a tenant that is not served", func(t *testing.T) {
		if err := bootstrap.RotateAdminCommand(t.Context(), cfg, []string{"--apply", "delta", t.TempDir()}, &bytes.Buffer{}); err == nil {
			t.Error("accepted")
		}
	})

	t.Run("a linked administrator keeps no password", func(t *testing.T) {
		beforeLink, afterLink, again := t.TempDir(), t.TempDir(), t.TempDir()
		rotate := func(dir string) {
			t.Helper()
			if err := bootstrap.RotateAdminCommand(t.Context(), cfg, []string{"--apply", "gamma", dir}, &bytes.Buffer{}); err != nil {
				t.Fatal(err)
			}
		}
		rotate(beforeLink)
		app.exec(t, "gamma", `UPDATE users SET oidc_sub = 'sub-first-admin' WHERE username = $1`, firstAdminName)

		count := len(made)
		rotate(afterLink)
		if got := app.firstAdminPassword(t, "gamma"); got != (passwordRow{Hash: userdom.NoPassword}) {
			t.Errorf("stored: %+v", got)
		}
		if _, err := os.Stat(filepath.Join(afterLink, "gamma.password")); len(made) != count || !os.IsNotExist(err) {
			t.Error("a password was made for a linked account")
		}

		app.undoRotation(t, cfg, "gamma", beforeLink)
		if got := app.firstAdminPassword(t, "gamma"); got.Hash != userdom.NoPassword {
			t.Error("the undo from before the link gave the account a password")
		}

		rotate(again)
		if files, err := os.ReadDir(again); err != nil || len(files) != 0 {
			t.Errorf("nothing was left to do, yet %d files were written (%v)", len(files), err)
		}
	})
}

// undoRotation runs the script as a role that row level security applies to, so
// a script that names no tenant, or the wrong one, would change nothing.
func (a *multiTenantApp) undoRotation(t *testing.T, cfg *config.Config, tenant, dir string) {
	t.Helper()
	tc, ok := cfg.Tenant(tenant)
	if !ok {
		t.Fatalf("no tenant %s", tenant)
	}
	db, err := sql.Open("pgx", tc.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	script := readPrivateFile(t, filepath.Join(dir, tenant+".undo.sql"))
	if _, err := db.ExecContext(t.Context(), "SET ROLE "+webhookAppRole+";\n"+script); err != nil {
		t.Fatalf("undo: %v", err)
	}
}
