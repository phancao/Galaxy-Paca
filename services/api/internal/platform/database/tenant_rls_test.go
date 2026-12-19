package database_test

// SPA-14150 (SPA-9345, ADR-051): tenant_id + FORCE RLS as a second layer
// behind Paca's per-tenant databases. Real PostgreSQL only — the point is what
// Postgres itself refuses — so these need PACA_TEST_PG_ADMIN_DSN like the
// app-role tests beside them, and skip loudly without it.
//
// The scenario the layer exists for: a request carrying a token of tenant A
// reaches tenant B's database (a routing bug, a wrong DSN). It must read no
// row and write none.

import (
	"context"
	"database/sql"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jmoiron/sqlx"

	"github.com/Paca-AI/api/internal/platform/database"
	"github.com/Paca-AI/api/migrations"
)

// tenantOwnerDB creates a fresh database and returns an owner pool and DSN,
// WITHOUT migrating it.
func tenantOwnerDB(t *testing.T, name string) (*sql.DB, string) {
	t.Helper()
	admin := adminDSN(t)
	a, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	ctx := context.Background()
	_, _ = a.ExecContext(ctx, `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`)
	if _, err := a.ExecContext(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatal(err)
	}
	dsn := withDB(admin, name)
	owner, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	return owner, dsn
}

// tenantAppPool provisions the app role on the database and opens the pool
// the API opens: app role, binding app.tenant_id per statement, default
// tenant = the database's own.
func tenantAppPool(t *testing.T, owner *sql.DB, ownerDSN, tenant string) *sqlx.DB {
	t.Helper()
	if err := database.ProvisionAppRole(context.Background(), owner, ownerDSN, appRole); err != nil {
		t.Fatal(err)
	}
	dsn, err := database.AppRoleDSN(ownerDSN, appRole)
	if err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(database.Config{DSN: dsn, Tenant: database.TenantKey(tenant)},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func count(t *testing.T, ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, query string) int {
	t.Helper()
	var n int
	if err := q.QueryRowContext(ctx, query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestTokenOfTenantAInTenantBsDatabaseSeesNothing(t *testing.T) {
	ctx := context.Background()
	owner, dsn := tenantOwnerDB(t, "paca_rls_beta")
	if err := database.RunMigrationsFSForTenant(owner, migrations.FS, "beta"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	app := tenantAppPool(t, owner, dsn, "beta")
	// One connection: every step below reuses the SAME session, so a tenant
	// left behind by the previous statement would show.
	app.SetMaxOpenConns(1)

	asBeta := database.WithTenant(ctx, "beta")
	asAlpha := database.WithTenant(ctx, "alpha")

	// Tenant B's own request writes and reads its row — the positive control.
	if _, err := app.ExecContext(asBeta, `INSERT INTO projects (name) VALUES ('beta-project')`); err != nil {
		t.Fatalf("beta insert: %v", err)
	}
	if n := count(t, asBeta, app, `SELECT count(*) FROM projects`); n != 1 {
		t.Fatalf("beta sees %d projects, want 1", n)
	}
	// Work with no request tenant (worker, seed) runs as the pool's own.
	if n := count(t, ctx, app, `SELECT count(*) FROM projects`); n != 1 {
		t.Fatalf("pool default sees %d projects, want 1", n)
	}

	// A token of tenant A, served from B's database: reads nothing…
	if n := count(t, asAlpha, app, `SELECT count(*) FROM projects`); n != 0 {
		t.Fatalf("tenant alpha read %d of beta's projects", n)
	}
	// …inside a transaction too (SET LOCAL path)…
	tx, err := app.BeginTxx(asAlpha, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, asAlpha, tx, `SELECT count(*) FROM projects`); n != 0 {
		t.Fatalf("tenant alpha read %d of beta's projects in a transaction", n)
	}
	_ = tx.Rollback()
	// …changes nothing…
	res, err := app.ExecContext(asAlpha, `UPDATE projects SET name = 'pwned'`)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 0 {
		t.Fatalf("tenant alpha updated %d of beta's projects", n)
	}
	res, err = app.ExecContext(asAlpha, `DELETE FROM projects`)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 0 {
		t.Fatalf("tenant alpha deleted %d of beta's projects", n)
	}
	// …and cannot write: the row would default to beta, the session says alpha.
	_, err = app.ExecContext(asAlpha, `INSERT INTO projects (name) VALUES ('alpha-into-beta')`)
	if sqlState(err) != "42501" {
		t.Fatalf("tenant alpha insert into beta's database: want RLS refusal (42501), got %v", err)
	}
	// Even naming its own tenant on the row: Postgres pins this database to beta (D3).
	_, err = app.ExecContext(asAlpha, `INSERT INTO projects (name, tenant_id) VALUES ('alpha-row', 'alpha')`)
	if sqlState(err) != "23514" {
		t.Fatalf("an alpha row in beta's database: want CHECK refusal (23514), got %v", err)
	}

	// The same connection, right after: beta's request is not left with alpha.
	if n := count(t, asBeta, app, `SELECT count(*) FROM projects WHERE name = 'beta-project'`); n != 1 {
		t.Fatalf("beta sees %d of its project after alpha's statements, want 1", n)
	}

	// Whatever a previous statement set on the session (a plugin's SQL, say),
	// the next one is bound afresh from its own context.
	if _, err := app.ExecContext(asBeta, `SELECT set_config('app.tenant_id', 'alpha', false)`); err != nil {
		t.Fatal(err)
	}
	if n := count(t, asBeta, app, `SELECT count(*) FROM projects`); n != 1 {
		t.Fatalf("a stale session setting leaked into the next statement: beta sees %d, want 1", n)
	}
}

func TestSessionWithNoTenantBoundSeesNothing(t *testing.T) {
	ctx := context.Background()
	owner, dsn := tenantOwnerDB(t, "paca_rls_unbound")
	if err := database.RunMigrationsFSForTenant(owner, migrations.FS, "beta"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	app := tenantAppPool(t, owner, dsn, "beta")
	if _, err := app.ExecContext(ctx, `INSERT INTO projects (name) VALUES ('p')`); err != nil {
		t.Fatal(err)
	}
	// A plain pool on the app role that never binds app.tenant_id: the
	// policy is closed, not permissive-when-unset.
	raw := appPool(t, dsn, appRole)
	if n := count(t, ctx, raw, `SELECT count(*) FROM projects`); n != 0 {
		t.Fatalf("unbound session read %d projects, want 0", n)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO projects (name) VALUES ('q')`); sqlState(err) != "42501" {
		t.Fatalf("unbound insert: want RLS refusal (42501), got %v", err)
	}
	// The marker is the owner's: the app role cannot read or rewrite it.
	mustDeny(t, raw, `SELECT * FROM __tenant`)
	mustDeny(t, raw, `UPDATE __tenant SET tenant = 'alpha'`)
}

func TestEveryTableCarriesTenantUnderForcedRLS(t *testing.T) {
	ctx := context.Background()
	owner, _ := tenantOwnerDB(t, "paca_rls_shape")
	if err := database.RunMigrationsFSForTenant(owner, migrations.FS, "beta"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	// Twice more: every boot re-runs every file.
	for i := 0; i < 2; i++ {
		if err := database.RunMigrationsFSForTenant(owner, migrations.FS, "beta"); err != nil {
			t.Fatalf("re-run %d: %v", i+1, err)
		}
	}
	rows, err := owner.QueryContext(ctx, `
		SELECT c.relname,
		       coalesce(a.attnotnull, false),
		       coalesce(pg_get_expr(d.adbin, d.adrelid), ''),
		       c.relrowsecurity, c.relforcerowsecurity,
		       coalesce((SELECT pg_get_expr(polqual, polrelid) || ' | ' || pg_get_expr(polwithcheck, polrelid)
		                   FROM pg_policy WHERE polrelid = c.oid AND polname = 'tenant_isolation'), ''),
		       (SELECT count(*) FROM pg_constraint WHERE conrelid = c.oid AND contype = 'c'
		                AND pg_get_constraintdef(oid) LIKE '%tenant_id = ''beta''%')
		  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		  LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped
		  LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		 WHERE n.nspname = 'public' AND c.relkind = 'r' AND c.relname <> '__tenant'
		 ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	seen := 0
	for rows.Next() {
		var name, def, policy string
		var notNull, rls, forced bool
		var checks int
		if err := rows.Scan(&name, &notNull, &def, &rls, &forced, &policy, &checks); err != nil {
			t.Fatal(err)
		}
		seen++
		if !notNull || def != "paca_db_tenant()" {
			t.Errorf("%s: tenant_id not null=%v default=%q", name, notNull, def)
		}
		if !rls || !forced {
			t.Errorf("%s: rls=%v force=%v", name, rls, forced)
		}
		want := "(tenant_id = current_setting('app.tenant_id'::text, true)) | (tenant_id = current_setting('app.tenant_id'::text, true))"
		if policy != want {
			t.Errorf("%s: tenant_isolation = %q", name, policy)
		}
		if checks != 1 {
			t.Errorf("%s: %d CHECKs pinning tenant beta, want 1", name, checks)
		}
	}
	if seen < 10 {
		t.Fatalf("only %d tables checked", seen)
	}
}

func TestDatabaseMarkedForAnotherTenantIsRefused(t *testing.T) {
	owner, _ := tenantOwnerDB(t, "paca_rls_marker")
	if err := database.RunMigrationsFSForTenant(owner, migrations.FS, "beta"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	// The configuration now points tenant alpha at beta's database.
	err := database.RunMigrationsFSForTenant(owner, migrations.FS, "alpha")
	if err == nil || !strings.Contains(err.Error(), "belongs to tenant beta") {
		t.Fatalf("want a refusal naming beta, got %v", err)
	}
	// Nor can a run that names no tenant stamp an unmarked database.
	fresh, _ := tenantOwnerDB(t, "paca_rls_unmarked")
	if _, err := fresh.ExecContext(context.Background(), `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	tx, err := fresh.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := fs.ReadFile(migrations.FS, "000034_tenant_marker.sql")
	_, err = tx.ExecContext(context.Background(), string(b))
	_ = tx.Rollback()
	if err == nil || !strings.Contains(err.Error(), "refusing to guess") {
		t.Fatalf("unbound stamp: want a refusal, got %v", err)
	}
}

// withoutTenantLayer is the migration set as it was before SPA-14150.
func withoutTenantLayer(t *testing.T) fs.FS {
	t.Helper()
	out := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "000034_tenant_marker.sql" || e.Name() == "900000_tenant_rls.sql" {
			continue
		}
		b, err := fs.ReadFile(migrations.FS, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = &fstest.MapFile{Data: b}
	}
	return out
}

func TestExistingRowsAreStampedWithTheDatabasesTenant(t *testing.T) {
	ctx := context.Background()
	owner, _ := tenantOwnerDB(t, "paca_rls_backfill")
	if err := database.RunMigrationsFSForTenant(owner, withoutTenantLayer(t), "beta"); err != nil {
		t.Fatalf("old migrations: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO projects (name) VALUES ('old-1'), ('old-2')`,
	} {
		if _, err := owner.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.RunMigrationsFSForTenant(owner, migrations.FS, "beta"); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if n := count(t, ctx, owner, `SELECT count(*) FROM projects WHERE tenant_id = 'beta'`); n != 2 {
		t.Fatalf("%d projects stamped beta, want 2", n)
	}
	if n := count(t, ctx, owner, `SELECT count(*) FROM projects WHERE tenant_id IS DISTINCT FROM 'beta'`); n != 0 {
		t.Fatalf("%d projects not stamped beta", n)
	}
}

func TestRowsOfAnotherTenantAreNeverReassigned(t *testing.T) {
	ctx := context.Background()
	owner, _ := tenantOwnerDB(t, "paca_rls_foreign")
	if err := database.RunMigrationsFSForTenant(owner, withoutTenantLayer(t), "beta"); err != nil {
		t.Fatalf("old migrations: %v", err)
	}
	for _, q := range []string{
		`ALTER TABLE projects ADD COLUMN tenant_id text`,
		`INSERT INTO projects (name, tenant_id) VALUES ('mine', NULL), ('stray', 'alpha')`,
	} {
		if _, err := owner.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	err := database.RunMigrationsFSForTenant(owner, migrations.FS, "beta")
	if err == nil || !strings.Contains(err.Error(), "not reassigning") {
		t.Fatalf("want a refusal to reassign alpha's row, got %v", err)
	}
	if n := count(t, ctx, owner, `SELECT count(*) FROM projects WHERE tenant_id = 'alpha'`); n != 1 {
		t.Fatalf("alpha's row was touched")
	}
}
