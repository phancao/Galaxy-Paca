package plugin

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	plugindom "github.com/Paca-AI/api/internal/domain/plugin"
)

// MigrationRunner runs plugin-owned SQL migration files within the plugin's
// dedicated PostgreSQL schema namespace.
//
// Each plugin schema is named after the plugin (see schemaName).  A
// plugin_schema_migrations tracking table is created within the schema on
// first use to record which migration files have already been applied.
// Migrations are run in lexicographic filename order and are idempotent.
//
// Everything here runs on the plugin's own database role, which owns that
// schema and nothing else, so a migration reaches no other data either.
type MigrationRunner struct {
	db    ScopedDatabase
	store *Store
	log   *slog.Logger
}

// maxMigrationTime bounds all pending migrations of one plugin together.
const maxMigrationTime = 5 * time.Minute

// NewMigrationRunner creates a MigrationRunner.
func NewMigrationRunner(db ScopedDatabase, store *Store, log *slog.Logger) *MigrationRunner {
	return &MigrationRunner{db: db, store: store, log: log}
}

// quoteIdentifier safely quotes a PostgreSQL identifier to prevent SQL injection.
// It doubles any embedded quotes and wraps the result in double quotes.
func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// Create sets up the database role and schema of a plugin that is about to be
// registered. A schema that is already there must not become its data.
func (mr *MigrationRunner) Create(ctx context.Context, pluginName string) error {
	if err := checkPluginDB(mr.db, pluginName); err != nil {
		return err
	}
	return mr.db.Create(ctx, pluginName, schemaName(pluginName))
}

// Discard removes the schema Create just made, when the installation it was made
// for failed. It runs as the plugin's role, which can remove nothing else.
func (mr *MigrationRunner) Discard(ctx context.Context, pluginName string) error {
	db, err := openPluginDB(ctx, mr.db, pluginName)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, "DROP SCHEMA "+quoteIdentifier(schemaName(pluginName))+" CASCADE")
	return err
}

// Adopt gives an already registered plugin the schema it has used so far.
func (mr *MigrationRunner) Adopt(ctx context.Context, pluginName string) error {
	if err := checkPluginDB(mr.db, pluginName); err != nil {
		return err
	}
	return mr.db.Adopt(ctx, pluginName, schemaName(pluginName))
}

// Run applies any new migration files for the given plugin.
// It creates the plugin schema and migrations tracking table if they do not
// exist, then applies files that are not yet recorded there.
//
// Nothing runs unless all of the plugin's files are the installed ones; then
// the error is ErrFilesNotVerified.
func (mr *MigrationRunner) Run(ctx context.Context, p plugindom.Plugin) error {
	pluginName := p.Name
	ctx, cancel := context.WithTimeout(ctx, maxMigrationTime)
	defer cancel()

	if err := checkPluginDB(mr.db, pluginName); err != nil {
		return fmt.Errorf("plugin migration %q: %w", pluginName, err)
	}
	pkg, err := mr.store.Verified(ctx, p)
	if err != nil {
		return fmt.Errorf("plugin migration: %w", err)
	}

	// 1. Ensure the plugin's role and schema exist, and connect as that role.
	db, err := openPluginDB(ctx, mr.db, pluginName)
	if err != nil {
		return fmt.Errorf("plugin migration %q: %w", pluginName, err)
	}
	defer func() { _ = db.Close() }()
	quotedSchema := quoteIdentifier(schemaName(pluginName))

	// 2. Ensure the plugin KV store table exists (used by paca.storage_* host fns).
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS `+quotedSchema+`.plugin_kv (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL DEFAULT ''
		)`); err != nil {
		return fmt.Errorf("plugin migration %q: create plugin_kv: %w", pluginName, err)
	}

	// 3. Ensure the migrations tracking table exists.
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS `+quotedSchema+`.plugin_schema_migrations (
			filename   TEXT        PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`); err != nil {
		return fmt.Errorf("plugin migration %q: create migrations table: %w", pluginName, err)
	}

	// 4. Determine which migrations have already been applied.
	rows, err := db.QueryContext(ctx,
		"SELECT filename FROM "+quotedSchema+".plugin_schema_migrations")
	if err != nil {
		return fmt.Errorf("plugin migration %q: query applied: %w", pluginName, err)
	}
	applied := make(map[string]struct{})
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		applied[name] = struct{}{}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("plugin migration %q: scan applied: %w", pluginName, err)
	}

	// 5. Apply pending migrations, as verified above, in a transaction per file.
	for _, f := range pkg.Migrations {
		if _, ok := applied[f.Name]; ok {
			continue // already applied
		}

		mr.log.Info("plugin: applying migration", "plugin", pluginName, "file", f.Name)

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("plugin migration %q %q: begin tx: %w", pluginName, f.Name, err)
		}

		// Set search path so the plugin SQL can reference tables without schema prefix.
		if _, err := tx.ExecContext(ctx, "SET LOCAL search_path TO "+quotedSchema); err != nil {
			tx.Rollback() //nolint:errcheck
			return fmt.Errorf("plugin migration %q %q: set search_path: %w", pluginName, f.Name, err)
		}

		if _, err := tx.ExecContext(ctx, f.SQL); err != nil {
			tx.Rollback() //nolint:errcheck
			return fmt.Errorf("plugin migration %q %q: exec: %w", pluginName, f.Name, err)
		}

		if _, err := tx.ExecContext(ctx,
			"INSERT INTO "+quotedSchema+".plugin_schema_migrations (filename) VALUES ($1)", f.Name); err != nil {
			tx.Rollback() //nolint:errcheck
			return fmt.Errorf("plugin migration %q %q: record: %w", pluginName, f.Name, err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("plugin migration %q %q: commit: %w", pluginName, f.Name, err)
		}
		mr.log.Info("plugin: migration applied", "plugin", pluginName, "file", f.Name)
	}

	return nil
}
