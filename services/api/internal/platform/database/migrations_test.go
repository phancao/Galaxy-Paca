package database

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// The runner binds app.tenant_id with Postgres' set_config before every file
// (SPA-14150); give SQLite a stand-in that records what it was bound to.
var lastBoundTenant string

func init() {
	sql.Register("sqlite3_set_config", &sqlite3.SQLiteDriver{
		ConnectHook: func(c *sqlite3.SQLiteConn) error {
			return c.RegisterFunc("set_config", func(name, value string, local bool) string {
				lastBoundTenant = name + "=" + value
				return value
			}, false)
		},
	})
}

func openSQLite(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3_set_config", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestRunMigrations_Success(t *testing.T) {
	db := openSQLite(t)
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "0001_create.sql"), []byte("CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT);"), 0o644); err != nil {
		t.Fatalf("write migration 1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "0002_seed.sql"), []byte("INSERT INTO users(name) VALUES('alice');"), 0o644); err != nil {
		t.Fatalf("write migration 2: %v", err)
	}

	if err := RunMigrations(db, dir); err != nil {
		t.Fatalf("RunMigrations returned error: %v", err)
	}

	var count int
	if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM users").Scan(&count); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 seeded user, got %d", count)
	}
	if lastBoundTenant != TenantGUC+"="+NamelessTenant {
		t.Fatalf("migrations ran with %q bound, want the nameless tenant", lastBoundTenant)
	}
	if err := RunMigrationsForTenant(db, dir, " KiemThu "); err == nil {
		t.Fatal("re-running a plain CREATE TABLE should fail (and has bound the tenant first)")
	}
	if lastBoundTenant != TenantGUC+"=kiemthu" {
		t.Fatalf("migrations ran with %q bound, want app.tenant_id=kiemthu", lastBoundTenant)
	}
}

func TestRunMigrations_MissingDir(t *testing.T) {
	db := openSQLite(t)
	err := RunMigrations(db, filepath.Join(t.TempDir(), "does-not-exist"))
	if err == nil {
		t.Fatal("expected error for missing migration dir")
	}
	if !strings.Contains(err.Error(), "migrations: read dir") {
		t.Fatalf("expected read dir error, got %v", err)
	}
}

func TestRunMigrations_InvalidSQL(t *testing.T) {
	db := openSQLite(t)
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "0001_bad.sql"), []byte("this is not sql"), 0o644); err != nil {
		t.Fatalf("write migration: %v", err)
	}

	err := RunMigrations(db, dir)
	if err == nil {
		t.Fatal("expected SQL execution error")
	}
	if !strings.Contains(err.Error(), "migrations: exec") {
		t.Fatalf("expected exec wrapper error, got %v", err)
	}
}
