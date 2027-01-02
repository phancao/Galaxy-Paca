package postgres

// Galaxy identity-sync (ADR-040) extensions to UserRepository: lookups that
// see soft-deleted rows and the restore writer used by the Vortex
// user.changed webhook (service/nexussync).  Kept in a separate file so the
// upstream user_repository.go stays rebase-friendly, mirroring
// user_oidc_repository.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	userdom "github.com/Paca-AI/api/internal/domain/user"
)

// FindByOIDCSubIncludingDeleted returns the user linked to the given OIDC
// subject even when the row is soft-deleted, or userdom.ErrNotFound.
//
// Only open accounts hold a subject exclusively (migration 000032), so several
// closed rows may share one. The open account wins, then the one closed last:
// the latest decision about the person is the one that counts.
func (r *UserRepository) FindByOIDCSubIncludingDeleted(ctx context.Context, sub string) (*userdom.User, error) {
	var row userReadRow
	err := r.db.GetContext(ctx, &row, `
		SELECT `+userReadCols+`
		FROM users
		`+userReadJoin+`
		WHERE users.oidc_sub = $1
		ORDER BY (users.deleted_at IS NULL) DESC, users.deleted_at DESC, users.id
		LIMIT 1`, sub)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, userdom.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("user repo: find by oidc sub including deleted: %w", err)
	}
	return rowToEntity(&row), nil
}

// CloseByIdentity implements userdom.DeactivationStore. An account matched by
// email only is linked while it is closed, or nothing could find it again when
// the person returns; like any first link, that drops its password.
func (r *UserRepository) CloseByIdentity(ctx context.Context, id uuid.UUID, sub string) (bool, error) {
	return r.changed(ctx, "close by identity", `
		UPDATE users SET deleted_at = $1, updated_at = $1, deactivation_reason = $2,`+
		fmt.Sprintf(dropPasswordOnFirstLink, "$3")+`
		  oidc_sub = COALESCE(oidc_sub, NULLIF($3, ''))
		WHERE id = $4 AND deleted_at IS NULL AND NOT is_service`,
		time.Now().UTC(), userdom.DeactivatedByIdentity, sub, id.String())
}

// ReopenByIdentity implements userdom.DeactivationStore. The reason is part of
// the statement, so a decision an admin takes meanwhile is never undone.
func (r *UserRepository) ReopenByIdentity(ctx context.Context, id uuid.UUID) (bool, error) {
	return r.changed(ctx, "reopen by identity", `
		UPDATE users SET deleted_at = NULL, deactivation_reason = NULL, updated_at = $1
		WHERE id = $2 AND deleted_at IS NOT NULL AND deactivation_reason = $3`,
		time.Now().UTC(), id.String(), userdom.DeactivatedByIdentity)
}

// Reactivate implements userdom.DeactivationStore.
func (r *UserRepository) Reactivate(ctx context.Context, id uuid.UUID) error {
	_, err := r.changed(ctx, "reactivate", `
		UPDATE users SET deleted_at = NULL, deactivation_reason = NULL, updated_at = $1
		WHERE id = $2 AND deleted_at IS NOT NULL`, time.Now().UTC(), id.String())
	return err
}

// changed runs one UPDATE and reports whether it touched a row. Reopening can
// collide with an open account that took the username, email or subject.
func (r *UserRepository) changed(ctx context.Context, what, query string, args ...any) (bool, error) {
	res, err := r.db.ExecContext(ctx, query, args...)
	if err != nil {
		if mapped := mapUserUniqueViolation(err); mapped != nil {
			return false, mapped
		}
		return false, fmt.Errorf("user repo: %s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("user repo: %s: %w", what, err)
	}
	return n > 0, nil
}
