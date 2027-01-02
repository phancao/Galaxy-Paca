// Package userdom holds the user aggregate and its domain contracts.
package userdom

import (
	"time"

	"github.com/google/uuid"
)

// Role constants for user roles.
const (
	RoleUser  = "USER"
	RoleAdmin = "ADMIN"
)

// Reasons an account is closed (users.deactivation_reason, migration 000036).
const (
	// DeactivatedByIdentity: Identity no longer lists the person as an active
	// member of this tenant. The only reason that is undone automatically.
	DeactivatedByIdentity = "identity"
	// DeactivatedByAdmin: a person closed the account in Paca.
	DeactivatedByAdmin = "admin"
)

// User is the core user aggregate.  PasswordHash must never leave the domain
// boundary; the transport layer uses DTOs without this field.
type User struct {
	ID                 uuid.UUID
	Username           string
	PasswordHash       string
	FullName           string
	MustChangePassword bool
	// RoleID is the foreign-key reference to the global_roles table.
	RoleID uuid.UUID
	// Role holds the role name populated by a JOIN on global_roles; it is not
	// stored directly in the users table.
	Role string
	// Email and OIDCSub are the Galaxy identity columns (migration 000022,
	// ADR-038): optional links to the Vortex OIDC issuer. Empty string means
	// "not linked" (stored as NULL); uniqueness is enforced by partial unique
	// indexes over non-null values only.
	Email   string
	OIDCSub string
	// IsService (Galaxy ADR-038, migration 000023) marks non-human
	// service/bridge accounts so UIs can badge them and the directory-sync
	// reconciler recognizes them structurally. Default false.
	IsService bool
	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt *time.Time
	// DeactivationReason says why a closed account is closed (SPA-18987): one of
	// the Deactivated… constants, or empty when unknown.
	DeactivationReason string
	// LoadedRoleID is RoleID as the repository read it. Update writes the role
	// only when the two differ, so an edit of something else never brings back a
	// role taken away meanwhile (SPA-19181).
	LoadedRoleID uuid.UUID
	// SessionsRevokedBefore ends every session begun before it; nil ends none
	// (SPA-19181).
	SessionsRevokedBefore *time.Time
}

// EndedGrants counts what the repository's EndGrantsBefore changed. Sessions
// counts accounts: how many sessions each had is not recorded anywhere.
type EndedGrants struct {
	APIKeys, Memberships, GlobalRoles, Sessions, Closed int64
}

// IsVortexPerson reports whether u belongs to a person in Vortex, so that
// Identity can be asked about them. Service accounts do not, nor do accounts
// never linked to Vortex (the break-glass administrator) or linked to a subject
// that is no Vortex user id: Identity only knows people by their UUID.
func (u *User) IsVortexPerson() bool {
	id, err := uuid.Parse(u.OIDCSub)
	return err == nil && id.String() == u.OIDCSub && !u.IsService
}
