package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"

	"github.com/Paca-AI/api/internal/config"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/database"
)

// CheckAccounts writes, for every tenant, how many accounts hold a password and
// which of them should not (SPA-19168). It writes numbers only, never a name, an
// email or an id, and it only reads.
func CheckAccounts(ctx context.Context, cfg *config.Config, out io.Writer) error {
	var errs []error
	for _, tc := range cfg.Tenants {
		_, _ = fmt.Fprintf(out, "tenant %q\n", tc.Code)
		if err := checkTenantAccounts(ctx, tc, out); err != nil {
			errs = append(errs, fmt.Errorf("tenant %q: %w", tc.Code, err))
		}
	}
	return errors.Join(errs...)
}

// accountKinds sorts every account into exactly one kind, in the order of the
// report. Accounts that an earlier version created at the first sign-in hold the
// hash of a random secret nobody knows. It cannot be told from a real password,
// so they are counted as holding one.
var accountKinds = []struct{ kind, label string }{
	{"linked_with_password", "linked, password still stored"},
	{"linked", "linked, no password"},
	{"service_with_password", "not linked, service, password"},
	{"admin_with_password", "not linked, administrator, password"},
	{"other_with_password", "not linked, other, password"},
	{"without_password", "not linked, no password"},
}

const countAccountsByKind = `
	SELECT CASE
	         WHEN u.oidc_sub IS NOT NULL AND u.password_hash <> $1 THEN 'linked_with_password'
	         WHEN u.oidc_sub IS NOT NULL THEN 'linked'
	         WHEN u.password_hash = $1 THEN 'without_password'
	         WHEN u.is_service THEN 'service_with_password'
	         WHEN r.name IN ('ADMIN', 'SUPER_ADMIN') THEN 'admin_with_password'
	         ELSE 'other_with_password'
	       END AS kind,
	       count(*) FILTER (WHERE u.deleted_at IS NULL),
	       count(*) FILTER (WHERE u.deleted_at IS NOT NULL)
	FROM public.users u LEFT JOIN public.global_roles r ON r.id = u.role_id
	GROUP BY kind`

func checkTenantAccounts(ctx context.Context, tc config.TenantConfig, out io.Writer) error {
	type count struct{ open, closed int }
	counts := map[string]count{}
	err := readTenant(ctx, tc, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, countAccountsByKind, userdom.NoPassword)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var kind string
			var c count
			if err := rows.Scan(&kind, &c.open, &c.closed); err != nil {
				return err
			}
			counts[kind] = c
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}

	line := func(label string, c count) {
		_, _ = fmt.Fprintf(out, "  %-37s open=%d closed=%d\n", label, c.open, c.closed)
	}
	var all count
	for _, k := range accountKinds {
		c := counts[k.kind]
		all.open += c.open
		all.closed += c.closed
		line(k.label, c)
	}
	line("all accounts", all)
	if all.open+all.closed == 0 {
		// Every tenant has at least its seeded accounts.
		return errors.New("no account is visible; the numbers say nothing")
	}
	return nil
}

// readTenant runs fn in a read-only transaction on the tenant's database.
func readTenant(ctx context.Context, tc config.TenantConfig, fn func(tx *sql.Tx) error) error {
	return inTenant(ctx, tc, true, fn)
}

// inTenant runs fn in one transaction on the tenant's database, on a plain
// connection: the application's own one creates a database that is missing.
func inTenant(ctx context.Context, tc config.TenantConfig, readOnly bool, fn func(tx *sql.Tx) error) error {
	db, err := sql.Open("pgx", tc.DSN)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`,
		database.TenantGUC, database.TenantKey(tc.Code)); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
