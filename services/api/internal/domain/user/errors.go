package userdom

import "errors"

// Sentinel domain errors for the user aggregate.
var (
	ErrNotFound               = errors.New("user: not found")
	ErrUsernameTaken          = errors.New("user: username already in use")
	ErrForbidden              = errors.New("user: forbidden")
	ErrInvalidCurrentPassword = errors.New("user: incorrect current password")
	// ErrIdentityTaken indicates the email or oidc_sub is already linked to
	// another account (Galaxy ADR-038 partial unique indexes).
	ErrIdentityTaken = errors.New("user: email or oidc_sub already in use")
	// ErrDeactivated means the person's account here is closed and may not be
	// reopened, nor replaced by a second one, without a Paca admin (SPA-18987).
	ErrDeactivated = errors.New("user: account is deactivated; an administrator must reactivate it")
	// ErrSignsInWithVortex refuses to set a password on an account that is
	// linked to the Vortex sign-in (SPA-19168).
	ErrSignsInWithVortex = errors.New("user: the account signs in with Vortex and has no password here")
	// ErrIdentityManagedByDirectory refuses an email or oidc_sub supplied by
	// hand on a deployment with Vortex sign-in: both come only from Identity
	// (SPA-18928).
	ErrIdentityManagedByDirectory = errors.New("user: email and oidc_sub are managed in Vortex and cannot be set here")
)
