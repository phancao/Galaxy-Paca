package userdom

import (
	"context"

	"github.com/google/uuid"
)

// DeactivationStore is the optional repository capability behind closing and
// reopening accounts for a stated reason (SPA-18987). The postgres
// UserRepository implements it.
type DeactivationStore interface {
	// FindByOIDCSubIncludingDeleted returns the open account of the subject, or
	// else the one closed last.
	FindByOIDCSubIncludingDeleted(ctx context.Context, sub string) (*User, error)
	// CloseByIdentity closes an open, non-service account for the reason
	// DeactivatedByIdentity and links it to sub when it has no link yet,
	// which drops its password. It reports whether it changed anything.
	CloseByIdentity(ctx context.Context, id uuid.UUID, sub string) (bool, error)
	// ReopenByIdentity reopens an account closed for DeactivatedByIdentity and
	// no other. It reports whether it changed anything.
	ReopenByIdentity(ctx context.Context, id uuid.UUID) (bool, error)
	// Reactivate reopens an account whatever it was closed for.
	Reactivate(ctx context.Context, id uuid.UUID) error
	// ListIncludingDeactivated is List plus the closed accounts.
	ListIncludingDeactivated(ctx context.Context, offset, limit int) ([]*User, int64, error)
}

// Repository defines persistence operations for the user aggregate.
type Repository interface {
	FindByID(ctx context.Context, id uuid.UUID) (*User, error)
	FindByUsername(ctx context.Context, username string) (*User, error)
	// FindByUsernameIncludingDeleted returns a user by username even when
	// the row is soft-deleted.
	FindByUsernameIncludingDeleted(ctx context.Context, username string) (*User, error)
	// List returns a page of users and the total count of all users.
	List(ctx context.Context, offset, limit int) ([]*User, int64, error)
	Create(ctx context.Context, u *User) error
	Update(ctx context.Context, u *User) error
	Delete(ctx context.Context, id uuid.UUID) error
}
