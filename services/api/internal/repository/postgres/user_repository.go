// Package postgres provides sqlx-backed repository implementations.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	userdom "github.com/Paca-AI/api/internal/domain/user"
)

// userRecord is the sqlx write model for the users table. It mirrors the
// columns defined in 000001_init.sql.
type userRecord struct {
	ID                 string     `db:"id"`
	Username           string     `db:"username"`
	PasswordHash       string     `db:"password_hash"`
	FullName           string     `db:"full_name"`
	RoleID             string     `db:"role_id"`
	MustChangePassword bool       `db:"must_change_password"`
	CreatedAt          time.Time  `db:"created_at"`
	UpdatedAt          time.Time  `db:"updated_at"`
	DeletedAt          *time.Time `db:"deleted_at"`
}

// userReadRow is the result of a SELECT … JOIN global_roles used for all read
// operations so that the role name is always available alongside the FK.
type userReadRow struct {
	ID                 string     `db:"id"`
	Username           string     `db:"username"`
	PasswordHash       string     `db:"password_hash"`
	PasswordVersion    int64      `db:"password_version"`
	FullName           string     `db:"full_name"`
	RoleID             string     `db:"role_id"`
	RoleName           string     `db:"role_name"`
	MustChangePassword bool       `db:"must_change_password"`
	CreatedAt          time.Time  `db:"created_at"`
	UpdatedAt          time.Time  `db:"updated_at"`
	DeletedAt          *time.Time `db:"deleted_at"`
	// Galaxy (ADR-038): nullable identity-link columns from migration 000022
	// plus the service-account marker from migration 000023.
	Email     sql.NullString `db:"email"`
	OIDCSub   sql.NullString `db:"oidc_sub"`
	IsService bool           `db:"is_service"`
	// SPA-18987: why a closed account is closed (migration 000036).
	DeactivationReason sql.NullString `db:"deactivation_reason"`
}

// userReadCols and userReadJoin are shared by all read queries.
const (
	userReadCols = `users.id, users.username, users.password_hash, users.password_version, users.full_name, users.role_id, users.must_change_password, users.created_at, users.updated_at, users.deleted_at, users.email, users.oidc_sub, users.is_service, users.deactivation_reason, gr.name AS role_name`
	userReadJoin = `JOIN global_roles gr ON gr.id = users.role_id`
)

// UserRepository is the sqlx implementation of userdom.Repository.
type UserRepository struct {
	db *sqlx.DB
}

// NewUserRepository returns a new UserRepository.
func NewUserRepository(db *sqlx.DB) *UserRepository {
	return &UserRepository{db: db}
}

// List returns a page of non-deleted, non-system users ordered by creation
// date plus the total count across all pages.  The built-in agent bot account
// is excluded because it is an internal system identity, not a real user.
func (r *UserRepository) List(ctx context.Context, offset, limit int) ([]*userdom.User, int64, error) {
	return r.list(ctx, offset, limit, false)
}

// ListIncludingDeactivated is List plus the closed accounts.
func (r *UserRepository) ListIncludingDeactivated(ctx context.Context, offset, limit int) ([]*userdom.User, int64, error) {
	return r.list(ctx, offset, limit, true)
}

func (r *UserRepository) list(ctx context.Context, offset, limit int, deactivated bool) ([]*userdom.User, int64, error) {
	var total int64
	if err := r.db.GetContext(ctx, &total, `SELECT COUNT(*) FROM users WHERE (deleted_at IS NULL OR $1) AND username != '_paca_agent_bot'`, deactivated); err != nil {
		return nil, 0, fmt.Errorf("user repo: list count: %w", err)
	}

	var rows []userReadRow
	if err := r.db.SelectContext(ctx, &rows, `
		SELECT `+userReadCols+`
		FROM users
		`+userReadJoin+`
		WHERE (users.deleted_at IS NULL OR $3) AND users.username != '_paca_agent_bot'
		ORDER BY users.created_at ASC, users.id ASC
		OFFSET $1 LIMIT $2`, offset, limit, deactivated); err != nil {
		return nil, 0, fmt.Errorf("user repo: list: %w", err)
	}

	users := make([]*userdom.User, 0, len(rows))
	for i := range rows {
		users = append(users, rowToEntity(&rows[i]))
	}
	return users, total, nil
}

// FindByID returns the user with the given primary key, or userdom.ErrNotFound.
func (r *UserRepository) FindByID(ctx context.Context, id uuid.UUID) (*userdom.User, error) {
	var row userReadRow
	err := r.db.GetContext(ctx, &row, `
		SELECT `+userReadCols+`
		FROM users
		`+userReadJoin+`
		WHERE users.id = $1 AND users.deleted_at IS NULL`, id.String())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, userdom.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("user repo: find by id: %w", err)
	}
	return rowToEntity(&row), nil
}

// PasswordVersion returns the password version of an account, open or closed. An
// account that does not exist is at 0, like one whose password never changed:
// saying that it does not exist is left to whoever reads it.
func (r *UserRepository) PasswordVersion(ctx context.Context, subject string) (int64, error) {
	id, err := uuid.Parse(subject)
	if err != nil {
		return 0, nil //nolint:nilerr // names no account
	}
	var version int64
	err = r.db.GetContext(ctx, &version, `SELECT password_version FROM users WHERE id = $1`, id.String())
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("user repo: password version: %w", err)
	}
	return version, nil
}

// FindByUsername returns the user with the given username, or userdom.ErrNotFound.
func (r *UserRepository) FindByUsername(ctx context.Context, username string) (*userdom.User, error) {
	var row userReadRow
	err := r.db.GetContext(ctx, &row, `
		SELECT `+userReadCols+`
		FROM users
		`+userReadJoin+`
		WHERE users.username = $1 AND users.deleted_at IS NULL`, username)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, userdom.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("user repo: find by username: %w", err)
	}
	return rowToEntity(&row), nil
}

// FindByUsernameIncludingDeleted returns the user with the given username,
// including rows that were soft-deleted.
func (r *UserRepository) FindByUsernameIncludingDeleted(ctx context.Context, username string) (*userdom.User, error) {
	var row userReadRow
	err := r.db.GetContext(ctx, &row, `
		SELECT `+userReadCols+`
		FROM users
		`+userReadJoin+`
		WHERE users.username = $1`, username)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, userdom.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("user repo: find by username including deleted: %w", err)
	}
	return rowToEntity(&row), nil
}

// Create persists a new user record.
//
// Galaxy (ADR-038): the optional Email/OIDCSub identity links are written in
// the same INSERT (NULLIF keeps empty = NULL so the partial unique indexes
// never collide on the empty string), so an admin/directory-sync creation is
// atomic — a conflicting email or subject fails the whole INSERT and leaves no
// half-linked row behind. An account created linked gets no password, whatever
// the caller passed (SPA-19168).
func (r *UserRepository) Create(ctx context.Context, u *userdom.User) error {
	if u.SignsInWithVortex() {
		u.DropPassword()
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO users (id, username, password_hash, full_name, role_id, must_change_password, created_at, updated_at, deleted_at, email, oidc_sub, is_service)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, ''), NULLIF($11, ''), $12)`,
		u.ID.String(), u.Username, u.PasswordHash, u.FullName,
		u.RoleID.String(), u.MustChangePassword, u.CreatedAt, u.UpdatedAt, u.DeletedAt,
		u.Email, u.OIDCSub, u.IsService,
	)
	if err != nil {
		if mapped := mapUserUniqueViolation(err); mapped != nil {
			return mapped
		}
		return fmt.Errorf("user repo: create: %w", err)
	}
	return nil
}

// Update saves changes to an existing user record.
//
// Galaxy (ADR-038): is_service is included because every caller works on an
// entity freshly loaded by FindByID (reads populate the flag), so the value
// round-trips; email/oidc_sub stay EXCLUDED — those go through the dedicated
// SetOIDCIdentity/LinkOIDC writers so a stale entity can never clear a link.
// deleted_at is excluded for the same reason (SPA-18987): an edit that loaded
// the account before it was closed must not reopen it. So are the two password
// columns of a linked account (SPA-19168): an edit that loaded it before it was
// linked must not bring the dropped password back.
func (r *UserRepository) Update(ctx context.Context, u *userdom.User) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE users SET username = $1,
		  password_hash = CASE WHEN oidc_sub IS NULL THEN $2 ELSE password_hash END,
		  full_name = $3, role_id = $4,
		  must_change_password = CASE WHEN oidc_sub IS NULL THEN $5 ELSE must_change_password END,
		  updated_at = $6, is_service = $7
		WHERE id = $8`,
		u.Username, u.PasswordHash, u.FullName, u.RoleID.String(),
		u.MustChangePassword, u.UpdatedAt, u.IsService, u.ID.String(),
	)
	if err != nil {
		return fmt.Errorf("user repo: update: %w", err)
	}
	return nil
}

// Delete soft-deletes the user by setting deleted_at, as a person's decision:
// the account stays closed until a person reopens it.
func (r *UserRepository) Delete(ctx context.Context, id uuid.UUID) error {
	now := time.Now().UTC()
	_, err := r.db.ExecContext(ctx, `UPDATE users SET deleted_at = $1, deactivation_reason = $2 WHERE id = $3 AND deleted_at IS NULL`, now, userdom.DeactivatedByAdmin, id.String())
	if err != nil {
		return fmt.Errorf("user repo: delete: %w", err)
	}
	return nil
}

// -- mapping helpers ---------------------------------------------------------

func rowToEntity(row *userReadRow) *userdom.User {
	id, _ := uuid.Parse(row.ID)
	roleID, _ := uuid.Parse(row.RoleID)
	u := &userdom.User{
		ID:                 id,
		Username:           row.Username,
		PasswordHash:       row.PasswordHash,
		PasswordVersion:    row.PasswordVersion,
		FullName:           row.FullName,
		RoleID:             roleID,
		Role:               row.RoleName,
		MustChangePassword: row.MustChangePassword,
		Email:              row.Email.String,
		OIDCSub:            row.OIDCSub.String,
		IsService:          row.IsService,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
		DeletedAt:          row.DeletedAt,
		DeactivationReason: row.DeactivationReason.String,
	}
	// An account linked before SPA-19168 may still carry the flag. Its owner
	// cannot change the password, so honoring the flag would lock them out.
	if u.SignsInWithVortex() {
		u.MustChangePassword = false
	}
	return u
}

// mapUserUniqueViolation translates a users-table unique violation into the
// matching domain sentinel, or nil when err is not one (Galaxy ADR-038).
func mapUserUniqueViolation(err error) error {
	if err == nil || !isUniqueViolation(err) {
		return nil
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "uni_users_email"), strings.Contains(msg, "uni_users_oidc_sub"):
		return userdom.ErrIdentityTaken
	case strings.Contains(msg, "username"):
		return userdom.ErrUsernameTaken
	}
	return nil
}
