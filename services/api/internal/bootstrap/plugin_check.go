package bootstrap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/Paca-AI/api/internal/config"
	plugindom "github.com/Paca-AI/api/internal/domain/plugin"
	"github.com/Paca-AI/api/internal/platform/database"
	pluginrt "github.com/Paca-AI/api/internal/platform/plugin"
)

// newPluginStore is where the plugins of a tenant are read from.
func newPluginStore(cfg *config.Config, tc config.TenantConfig) (*pluginrt.Store, error) {
	return pluginrt.NewStore(context.Background(), pluginrt.StoreConfig{
		Store:       cfg.Plugins.Store,
		WASMDir:     cfg.Plugins.WASMDir,
		FrontendDir: cfg.Plugins.FrontendDir,
		MCPDir:      cfg.Plugins.MCPDir,
		S3Bucket:    tc.Bucket,
		S3Prefix:    cfg.Plugins.S3Prefix,
		S3Region:    cfg.Storage.Region,
		Pins:        cfg.Plugins.FilesSHA256,
	})
}

// CheckPlugins writes, for every tenant, each registered plugin with the hashes
// of its files on this server and those recorded or pinned for it, and whether
// this version would load it. It only reads, and works on a database this
// version has not migrated yet.
func CheckPlugins(ctx context.Context, cfg *config.Config, out io.Writer) error {
	var errs []error
	for _, tc := range cfg.Tenants {
		_, _ = fmt.Fprintf(out, "tenant %q\n", tc.Code)
		if err := checkTenantPlugins(ctx, cfg, tc, out); err != nil {
			errs = append(errs, fmt.Errorf("tenant %q: %w", tc.Code, err))
		}
	}
	return errors.Join(errs...)
}

func checkTenantPlugins(ctx context.Context, cfg *config.Config, tc config.TenantConfig, out io.Writer) error {
	store, err := newPluginStore(cfg, tc)
	if err != nil {
		return err
	}
	plugins, err := registeredPlugins(ctx, tc)
	if err != nil {
		return err
	}
	if len(plugins) == 0 {
		_, _ = fmt.Fprintln(out, "  no plugins")
	}
	orNone := func(s string) string {
		if s == "" {
			return "none"
		}
		return s
	}
	for _, p := range plugins {
		recorded := ""
		if len(p.Files) > 0 {
			recorded = p.Files.Digest()
		}
		verdict := "these files are loaded"
		if _, err := store.Verified(ctx, p); err != nil {
			verdict = "NOT loaded: " + err.Error()
		} else if !p.Enabled {
			verdict = "files are right, the plugin is turned off"
		}
		_, _ = fmt.Fprintf(out, "  %s %s enabled=%t\n", p.Name, p.Version, p.Enabled)
		onServer, listing := "unreadable", ""
		if pluginrt.ValidateName(p.Name) == nil {
			if pkg, err := store.ReadPackage(ctx, p.Name); err == nil {
				onServer = pkg.Hashes.Digest()
				for _, file := range slices.Sorted(maps.Keys(pkg.Hashes)) {
					listing += fmt.Sprintf("    %s  %s\n", pkg.Hashes[file], file)
				}
			}
		}
		_, _ = fmt.Fprintf(out, "    files on this server  %s\n    recorded at install   %s\n    pinned                %s\n"+
			"    outbound domains      %s\n    result                %s\n%s",
			onServer, orNone(recorded), orNone(cfg.Plugins.FilesSHA256[p.Name]),
			orNone(strings.Join(p.Manifest.OutboundDomains(), ", ")), verdict, listing)
	}
	return nil
}

// registeredPlugins reads the registry in a read-only transaction, on a plain
// connection: the application's own one creates a database that is missing.
func registeredPlugins(ctx context.Context, tc config.TenantConfig) ([]plugindom.Plugin, error) {
	db, err := sql.Open("pgx", tc.DSN)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`,
		database.TenantGUC, database.TenantKey(tc.Code)); err != nil {
		return nil, err
	}
	// Through to_jsonb, files_sha256 is NULL where the column does not exist yet.
	rows, err := tx.QueryContext(ctx, `
		SELECT name, version, enabled, manifest, COALESCE(to_jsonb(p) -> 'files_sha256', '{}')
		FROM public.plugins p ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var plugins []plugindom.Plugin
	for rows.Next() {
		var p plugindom.Plugin
		var manifest, files []byte
		if err := rows.Scan(&p.Name, &p.Version, &p.Enabled, &manifest, &files); err != nil {
			return nil, err
		}
		if p.Manifest, err = plugindom.UnmarshalManifest(manifest); err != nil {
			return nil, fmt.Errorf("manifest of %q: %w", p.Name, err)
		}
		if err := json.Unmarshal(files, &p.Files); err != nil {
			return nil, fmt.Errorf("files_sha256 of %q: %w", p.Name, err)
		}
		plugins = append(plugins, p)
	}
	return plugins, rows.Err()
}
