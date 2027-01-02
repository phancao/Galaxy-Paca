package userdom

import (
	"context"

	"github.com/google/uuid"
)

// CreateInput carries the data needed to create a new user.
// Role is optional and defaults to RoleUser when empty.
// MustChangePassword defaults to false when omitted.
type CreateInput struct {
	Username           string
	Password           string
	FullName           string
	Role               string
	MustChangePassword bool
	// Email / OIDCSub (Galaxy ADR-038): optionally pre-link the account to the
	// Vortex identity provider at creation time (admin/directory-sync path).
	// Empty means "not linked". The OIDC login path (galaxyauth) then finds
	// this same row by subject — no duplicate is ever JIT-created.
	Email   string
	OIDCSub string
	// IsService (Galaxy ADR-038): non-human service/bridge account marker.
	IsService bool
	// FromDirectory marks the platform's directory sync as the caller. Only
	// the sync door (/internal/tenant-users) sets it; leaving it false is the
	// safe default, because on a deployment with Vortex sign-in nobody else
	// may supply Email or OIDCSub (SPA-18928).
	FromDirectory bool
}

// UpdateProfileInput carries the self-service fields a user may change on
// their own account.
type UpdateProfileInput struct {
	FullName string
}

// AdminUpdateInput carries the fields an admin may change on any user account.
// All fields are optional; empty string means "leave unchanged".
type AdminUpdateInput struct {
	FullName string
	Role     string
	// Email / OIDCSub (Galaxy ADR-038): set or correct the Vortex identity
	// link. Nil means the caller did not send the field. An empty string
	// leaves the stored value untouched — this input can never CLEAR a link,
	// only set/replace it.
	Email   *string
	OIDCSub *string
	// IsService (Galaxy ADR-038): tri-state — nil leaves the flag unchanged.
	IsService *bool
	// FromDirectory: see CreateInput.FromDirectory.
	FromDirectory bool
}

// Service defines the user use-case contract.
type Service interface {
	GetByID(ctx context.Context, id uuid.UUID) (*User, error)
	// List returns a page of users and the total count.
	List(ctx context.Context, page, pageSize int) ([]*User, int64, error)
	ListGlobalPermissions(ctx context.Context, id uuid.UUID) ([]string, error)
	Create(ctx context.Context, in CreateInput) (*User, error)
	// UpdateProfile lets a user update their own profile.
	UpdateProfile(ctx context.Context, id uuid.UUID, in UpdateProfileInput) (*User, error)
	// AdminUpdate lets an admin update any user's profile, including their role.
	AdminUpdate(ctx context.Context, id uuid.UUID, in AdminUpdateInput) (*User, error)
	// ResetPassword replaces a user's password hash with the hash of newPassword.
	// It also sets MustChangePassword = true so the user is forced to change their
	// password on next login. An account linked to Vortex is refused with
	// ErrSignsInWithVortex.
	ResetPassword(ctx context.Context, id uuid.UUID, newPassword string) error
	// ChangeMyPassword lets a user change their own password. It verifies
	// currentPassword against the stored hash, then replaces it with
	// newPassword and clears MustChangePassword. An account linked to Vortex is
	// refused with ErrSignsInWithVortex.
	ChangeMyPassword(ctx context.Context, id uuid.UUID, currentPassword, newPassword string) error
	// Delete closes the account on a person's decision (DeactivatedByAdmin).
	Delete(ctx context.Context, id uuid.UUID) error
	// DeactivateByIdentity closes the account because Identity no longer lists
	// the person here. It reports whether it changed anything.
	DeactivateByIdentity(ctx context.Context, id uuid.UUID) (bool, error)
	// Reactivate reopens a closed account on a person's decision.
	Reactivate(ctx context.Context, id uuid.UUID) (*User, error)
	// ListIncludingDeactivated is List plus the closed accounts.
	ListIncludingDeactivated(ctx context.Context, page, pageSize int) ([]*User, int64, error)
}
