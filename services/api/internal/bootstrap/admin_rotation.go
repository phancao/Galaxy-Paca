package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/Paca-AI/api/internal/config"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/cache"
	"github.com/Paca-AI/api/internal/platform/database"
	redisRepo "github.com/Paca-AI/api/internal/repository/redis"
)

// The first administrator of a tenant has a password of that tenant's own
// (SPA-19262), or none once the account is linked to the Vortex sign-in
// (SPA-19168). This file brings an existing tenant there.

// RotateAdminCommand is "api accounts rotate-admin". It changes something only
// when told to apply, and then in the one tenant named.
func RotateAdminCommand(ctx context.Context, cfg *config.Config, args []string, out io.Writer) error {
	switch {
	case len(args) == 0:
		return previewAdminRotation(ctx, cfg, out)
	case len(args) == 3 && args[0] == "--apply":
		return rotateAdmin(ctx, cfg, args[1], args[2], out)
	default:
		return errors.New("usage: api accounts rotate-admin [--apply <tenant> <directory>]")
	}
}

// firstAdmin is the stored account that seedAdmin created.
type firstAdmin struct {
	id, hash   string
	mustChange bool
	linked     bool
	closed     bool
}

func findFirstAdmin(ctx context.Context, tx *sql.Tx, username, lock string) (firstAdmin, error) {
	var a firstAdmin
	err := tx.QueryRowContext(ctx, `
		SELECT id, password_hash, must_change_password, oidc_sub IS NOT NULL, deleted_at IS NOT NULL
		FROM public.users WHERE username = $1 `+lock, username).
		Scan(&a.id, &a.hash, &a.mustChange, &a.linked, &a.closed)
	if errors.Is(err, sql.ErrNoRows) {
		// Every tenant has one from its first start on.
		return a, errors.New("the first administrator is not visible; is ADMIN_USERNAME the one the tenant was created with?")
	}
	return a, err
}

// previewAdminRotation writes, for every tenant, what rotateAdmin would do. It
// only reads, and it writes numbers only, never a name or a password.
func previewAdminRotation(ctx context.Context, cfg *config.Config, out io.Writer) error {
	var errs []error
	for _, tc := range cfg.Tenants {
		tenant := database.TenantKey(tc.Code)
		_, _ = fmt.Fprintf(out, "tenant %q\n", tenant)
		var a firstAdmin
		keys := 0 // what apikeydom.APIKey.IsActive accepts
		if err := readTenant(ctx, tc, func(tx *sql.Tx) (err error) {
			if a, err = findFirstAdmin(ctx, tx, cfg.Admin.Username, ""); err != nil {
				return err
			}
			return tx.QueryRowContext(ctx, `
				SELECT count(*) FROM public.api_keys
				WHERE user_id = $1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())`, a.id).
				Scan(&keys)
		}); err != nil {
			errs = append(errs, fmt.Errorf("tenant %q: %w", tenant, err))
			continue
		}
		hasPassword := a.hash != userdom.NoPassword
		isConfigured := bcrypt.CompareHashAndPassword([]byte(a.hash), []byte(cfg.Admin.Password)) == nil
		for _, line := range []struct {
			label string
			holds bool
		}{
			{"not linked, gets a new password", !a.linked},
			{"linked, stored password is dropped", a.linked && hasPassword},
			{"linked, nothing to do", a.linked && !hasPassword},
			{"password is ADMIN_PASSWORD", isConfigured},
			{"closed, and stays closed", a.closed},
		} {
			n := 0
			if line.holds {
				n = 1
			}
			_, _ = fmt.Fprintf(out, "  %-37s %d\n", line.label, n)
		}
		_, _ = fmt.Fprintf(out, "  %-37s %d\n", "active API keys, not revoked by this", keys)
	}
	return errors.Join(errs...)
}

// rotateAdmin gives the first administrator of one tenant a new random password,
// or drops the stored one if the account is linked. Into dir it writes
//
//   - <tenant>.undo.sql, which puts back what was stored, and
//   - <tenant>.password, the new password, unless the account is linked.
//
// Both are on disk before the account changes, and neither overwrites a file:
// the undo of an earlier run may be the only copy of what was stored then.
//
// Every session of the account is then ended. That comes after the change: the
// other way round, someone could still sign in with the old password between
// the two and stay.
func rotateAdmin(ctx context.Context, cfg *config.Config, tenant, dir string, out io.Writer) error {
	var tc config.TenantConfig
	served := false
	for _, t := range cfg.Tenants {
		if database.TenantKey(t.Code) == tenant {
			tc, served = t, true
		}
	}
	if !served {
		return fmt.Errorf("this deployment does not serve tenant %q", tenant)
	}

	// Opened first, so that an unreachable Redis is found out before the change.
	client, err := cache.NewClient(tc.RedisURL, slog.New(slog.DiscardHandler))
	if err != nil {
		return fmt.Errorf("tenant %q: nothing was changed: %w", tenant, err)
	}
	defer func() { _ = client.Close() }()

	var written []string
	write := func(suffix, content string) error {
		path := filepath.Join(dir, tenant+suffix)
		err := writeNewFile(path, content)
		if err == nil {
			written = append(written, path)
		}
		return err
	}

	changed, dropped := 0, 0
	var a firstAdmin
	err = inTenant(ctx, tc, false, func(tx *sql.Tx) (err error) {
		a, err = findFirstAdmin(ctx, tx, cfg.Admin.Username, "FOR UPDATE")
		if err != nil {
			return err
		}
		if a.linked && a.hash == userdom.NoPassword {
			return nil
		}
		if err := write(".undo.sql", undoRotation(tenant, a)); err != nil {
			return err
		}
		hash := userdom.NoPassword
		if !a.linked {
			password := cfg.Admin.NewPassword()
			b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
			if err != nil {
				return err
			}
			if err := write(".password", password+"\n"); err != nil {
				return err
			}
			hash = string(b)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE public.users SET password_hash = $1, must_change_password = FALSE, updated_at = now()
			WHERE id = $2`, hash, a.id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("%d accounts would change, want 1", n)
		}
		if a.linked {
			dropped = 1
		} else {
			changed = 1
		}
		return nil
	})
	if err != nil && changed+dropped > 0 {
		// The commit failed, and it may still have reached the database.
		return fmt.Errorf("tenant %q: it is not known whether the change was saved; keep the files: %w", tenant, err)
	}
	if err != nil {
		for _, path := range written {
			err = errors.Join(err, os.Remove(path))
		}
		return fmt.Errorf("tenant %q: nothing was changed: %w", tenant, err)
	}
	_, _ = fmt.Fprintf(out, "tenant %q: new password=%d dropped=%d\n", tenant, changed, dropped)

	ended := time.Now()
	// No token outlives this. The minute is for a refresh already under way.
	life := max(cfg.JWT.AccessTTL, cfg.JWT.RefreshTTL, cfg.JWT.RefreshSessionTTL) + time.Minute
	if err := redisRepo.NewSessionEndings(client).EndSessions(ctx, a.id, ended, life); err != nil {
		return fmt.Errorf("tenant %q: THE SESSIONS WERE NOT ENDED, the password change above is saved; keep its files and run again with another directory: %w", tenant, err)
	}
	// Sessions are told apart by the second, and one begun in this second counts
	// as old. Whoever signs in after the command returns must not.
	time.Sleep(time.Until(ended.Truncate(time.Second).Add(time.Second)))
	_, _ = fmt.Fprintf(out, "tenant %q: sessions ended\n", tenant)
	return nil
}

// undoRotation is a script for psql. It changes nothing if the account was
// linked or unlinked since: a linked account must not get a password back.
func undoRotation(tenant string, a firstAdmin) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	return fmt.Sprintf(`BEGIN;
SELECT set_config(%s, %s, true);
UPDATE public.users SET password_hash = %s, must_change_password = %t, updated_at = now()
 WHERE id = %s AND (oidc_sub IS NOT NULL) = %t;
COMMIT;
`, quote(database.TenantGUC), quote(tenant), quote(a.hash), a.mustChange, quote(a.id), a.linked)
}

// writeNewFile writes a file only its owner can read, and fails if it exists.
func writeNewFile(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}
