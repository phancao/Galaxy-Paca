package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"

	userdom "github.com/Paca-AI/api/internal/domain/user"
)

// EndGrantsBefore ends, in one transaction, everything the person linked to sub
// was given in this tenant before leftAt: API keys, sessions, project
// memberships and a global role above userdom.RoleUser. What was given at
// leftAt or later stays. Without stillMember their open account is closed too.
//
// Memberships are soft-deleted, as when a person removes them, so tasks,
// comments and their authors stay. Service accounts are never touched. A repeat
// finds nothing left to end.
func (r *UserRepository) EndGrantsBefore(ctx context.Context, sub string, leftAt time.Time, stillMember bool) (userdom.EndedGrants, error) {
	var ended userdom.EndedGrants
	now := time.Now().UTC()
	leftAt = leftAt.UTC()

	err := WithTx(ctx, r.db, func(tx *sqlx.Tx) error {
		// Closed accounts count: one of them may be reopened later. The lock makes
		// two deliveries of one event take turns.
		var accounts []string
		if err := tx.SelectContext(ctx, &accounts, `
			SELECT id FROM users WHERE oidc_sub = $1 AND NOT is_service ORDER BY id FOR UPDATE`, sub); err != nil {
			return fmt.Errorf("lock accounts: %w", err)
		}
		if len(accounts) == 0 {
			return nil
		}
		var lowestRole string
		if err := tx.GetContext(ctx, &lowestRole, `SELECT id FROM global_roles WHERE name = $1`, userdom.RoleUser); err != nil {
			return fmt.Errorf("find role %s: %w", userdom.RoleUser, err)
		}

		for _, id := range accounts {
			for _, step := range []struct {
				what  string
				count *int64
				query string
				args  []any
			}{
				{"revoke api keys", &ended.APIKeys, `
					UPDATE api_keys SET revoked_at = $1
					WHERE user_id = $2 AND revoked_at IS NULL AND created_at < $3`,
					[]any{now, id, leftAt}},
				{"end memberships", &ended.Memberships, `
					UPDATE project_members SET deleted_at = $1
					WHERE user_id = $2 AND deleted_at IS NULL AND COALESCE(granted_at, created_at) < $3`,
					[]any{now, id, leftAt}},
				{"reset global role", &ended.GlobalRoles, `
					UPDATE users SET role_id = $4, role_granted_at = NULL, updated_at = $1
					WHERE id = $2 AND role_id <> $4 AND COALESCE(role_granted_at, created_at) < $3`,
					[]any{now, id, leftAt, lowestRole}},
				{"end sessions", &ended.Sessions, `
					UPDATE users SET sessions_revoked_before = $3, updated_at = $1
					WHERE id = $2 AND (sessions_revoked_before IS NULL OR sessions_revoked_before < $3)`,
					[]any{now, id, leftAt}},
			} {
				n, err := affected(tx.ExecContext(ctx, step.query, step.args...))
				if err != nil {
					return fmt.Errorf("%s: %w", step.what, err)
				}
				*step.count += n
			}
			if stillMember {
				continue
			}
			n, err := affected(tx.ExecContext(ctx, `
				UPDATE users SET deleted_at = $1, updated_at = $1, deactivation_reason = $2
				WHERE id = $3 AND deleted_at IS NULL`,
				now, userdom.DeactivatedByIdentity, id))
			if err != nil {
				return fmt.Errorf("close account: %w", err)
			}
			ended.Closed += n
		}
		return nil
	})
	if err != nil {
		return userdom.EndedGrants{}, fmt.Errorf("user repo: end grants: %w", err)
	}
	return ended, nil
}

func affected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
