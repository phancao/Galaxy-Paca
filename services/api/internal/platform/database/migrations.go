// Package database — migration runner.
package database

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// RunMigrations executes all *.sql files found in migrationsDir against db in
// lexicographic order, for the single nameless tenant (see
// RunMigrationsFSForTenant). Each file is run inside its own transaction so
// that a failed file is rolled back atomically; an error in any file halts
// the run.
func RunMigrations(db *sql.DB, migrationsDir string) error {
	return RunMigrationsForTenant(db, migrationsDir, "")
}

// RunMigrationsForTenant is RunMigrations for the database of tenant code.
func RunMigrationsForTenant(db *sql.DB, migrationsDir, code string) error {
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		return fmt.Errorf("migrations: read dir %q: %w", migrationsDir, err)
	}

	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".sql" {
			continue
		}

		path := filepath.Join(migrationsDir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("migrations: read %q: %w", path, err)
		}

		if err := execInTx(context.Background(), db, string(data), TenantKey(code)); err != nil {
			return fmt.Errorf("migrations: exec %q: %w", path, err)
		}
	}

	return nil
}

// RunMigrationsFS executes all *.sql files found in the root of fsys (in
// lexicographic order) against db, for the single nameless tenant of a
// deployment without SSO. Use RunMigrationsFSForTenant for a named tenant.
func RunMigrationsFS(db *sql.DB, fsys fs.FS) error {
	return RunMigrationsFSForTenant(db, fsys, "")
}

// RunMigrationsFSForTenant executes all *.sql files found in the root of fsys
// (in lexicographic order) against the database of tenant code. All SQL files
// must be idempotent (CREATE TABLE IF NOT EXISTS, INSERT … ON CONFLICT, etc.)
// so the function is safe to call on every startup in any environment. Each
// file is wrapped in its own transaction and rolled back atomically on error.
//
// Every file runs with app.tenant_id bound (SET LOCAL) to the tenant's key:
// 000034 stamps an unmarked database with it and refuses a database marked
// for another tenant (ADR-051 D2), and a non-superuser owner passes the
// tenant RLS policies (900000) when a later file touches rows.
func RunMigrationsFSForTenant(db *sql.DB, fsys fs.FS, code string) error {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return fmt.Errorf("migrations: read dir: %w", err)
	}

	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".sql" {
			continue
		}

		data, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return fmt.Errorf("migrations: read %q: %w", e.Name(), err)
		}

		if err := execInTx(context.Background(), db, string(data), TenantKey(code)); err != nil {
			return fmt.Errorf("migrations: exec %q: %w", e.Name(), err)
		}
	}

	return nil
}

// execInTx runs sqlStr inside a single transaction with app.tenant_id bound
// to tenant, rolling back on any error.
func execInTx(ctx context.Context, db *sql.DB, sqlStr, tenant string) error {
	tx, err := db.BeginTx(WithTenant(ctx, tenant), nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, TenantGUC, tenant); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("bind tenant: %w", err)
	}
	if _, err := tx.ExecContext(ctx, sqlStr); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
