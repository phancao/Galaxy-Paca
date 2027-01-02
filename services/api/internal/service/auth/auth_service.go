// Package auth implements the authentication service.
package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
)

// gracePeriod is the window in which a reused refresh token is treated as a
// concurrent/retry request rather than a stolen token.  The family is NOT
// revoked during this window, but the request is still rejected.
const gracePeriod = 5 * time.Second

// decoyHash is compared with when there is no password to check, so that the
// answer takes as long as for a wrong one. Its cost is that of every stored
// hash, bcrypt.DefaultCost, and its password was random and not kept.
const decoyHash = "$2a$10$gUsZMfPx9LwZozrTJhiODODFrs8Ms3hHCepqhTEvPdNrHdhu97FoK" //nolint:gosec // opens nothing

// RefreshTokenStore is the persistence contract for refresh-token rotation.
type RefreshTokenStore interface {
	// RecordFirstUse marks jti as used on the first call and returns nil.
	// Subsequent calls return the time of the first use.
	RecordFirstUse(ctx context.Context, jti string, ttl time.Duration) (*time.Time, error)
	// RevokeFamily marks the entire token family as revoked.
	RevokeFamily(ctx context.Context, familyID string, ttl time.Duration) error
	// IsFamilyRevoked returns true when the family has been revoked.
	IsFamilyRevoked(ctx context.Context, familyID string) (bool, error)
}

// MembershipChecker says whether the owner of an account may use this tenant
// now: nil, domainauth.ErrNotMember or domainauth.ErrMembershipUnavailable.
// Implemented by *membership.Gate.
type MembershipChecker interface {
	Check(ctx context.Context, u *userdom.User) error
}

// Service is the concrete implementation of domain/auth.Service.
type Service struct {
	users             userdom.Repository
	tokens            *jwttoken.Manager
	refreshStore      RefreshTokenStore
	refreshTTL        time.Duration
	refreshSessionTTL time.Duration
	membership        MembershipChecker // nil: nobody to ask (no Vortex)
	sessionMaxTTL     time.Duration     // 0: no limit
}

// WithMembership makes every refresh depend on the person still being a member
// of this tenant (SPA-18987). Returns the receiver for fluent wiring.
func (s *Service) WithMembership(m MembershipChecker) *Service {
	s.membership = m
	return s
}

// WithSessionMaxTTL bounds a session from the moment of sign-in, however often
// it is refreshed (SPA-18987). Returns the receiver for fluent wiring.
func (s *Service) WithSessionMaxTTL(limit time.Duration) *Service {
	s.sessionMaxTTL = limit
	return s
}

// sessionTTL returns how long a refresh token issued now may live in a session
// that began at signedInAt. Zero or less means the session is over.
func (s *Service) sessionTTL(rememberMe bool, signedInAt time.Time) time.Duration {
	ttl := s.refreshTTL
	if !rememberMe {
		ttl = s.refreshSessionTTL
	}
	if s.sessionMaxTTL > 0 {
		ttl = min(ttl, time.Until(signedInAt.Add(s.sessionMaxTTL)))
	}
	return ttl
}

// New returns a configured auth Service.
func New(users userdom.Repository, tokens *jwttoken.Manager, refreshStore RefreshTokenStore, refreshTTL, refreshSessionTTL time.Duration) *Service {
	return &Service{
		users:             users,
		tokens:            tokens,
		refreshStore:      refreshStore,
		refreshTTL:        refreshTTL,
		refreshSessionTTL: refreshSessionTTL,
	}
}

// Login validates credentials and returns a fresh token pair.
// When rememberMe is true, the refresh token uses the long-lived TTL
// (JWT_REFRESH_TTL); when false, the shorter session TTL is used
// (JWT_REFRESH_SESSION_TTL, default 24 h).
//
// An account linked to the Vortex sign-in cannot sign in here (SPA-19168). The
// refusal is that of a wrong password or an unknown name, in content and in
// time: each does the work of one comparison.
func (s *Service) Login(ctx context.Context, username, password string, rememberMe bool) (*domainauth.TokenPair, error) {
	u, err := s.users.FindByUsername(ctx, username)
	if err != nil && !errors.Is(err, userdom.ErrNotFound) {
		return nil, err
	}

	hash, allowed := decoyHash, false
	if err == nil && !u.SignsInWithVortex() {
		if _, err := bcrypt.Cost([]byte(u.PasswordHash)); err == nil {
			hash, allowed = u.PasswordHash, true
		}
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err != nil || !allowed {
		return nil, domainauth.ErrInvalidCredentials
	}
	if s.membership != nil {
		if err := s.membership.Check(ctx, u); err != nil {
			return nil, err
		}
	}

	// The version comes from the same read as the hash. If the password was replaced
	// since, this session has already ended.
	return s.issueSession(u, rememberMe, domainauth.SessionOrigin{SignedInAt: time.Now(), PasswordVersion: u.PasswordVersion})
}

// IssueSession mints a fresh token pair (a new session family) for a user
// whose identity a verified OIDC SSO login has already established (ADR-038).
// It must never be called with an unauthenticated user.
func (s *Service) IssueSession(_ context.Context, u *userdom.User, rememberMe bool) (*domainauth.TokenPair, error) {
	return s.issueSession(u, rememberMe, domainauth.SessionOrigin{SignedInAt: time.Now(), WithVortex: true})
}

func (s *Service) issueSession(u *userdom.User, rememberMe bool, origin domainauth.SessionOrigin) (*domainauth.TokenPair, error) {
	familyID := uuid.NewString()
	sub := u.ID.String()

	refreshTTL := s.sessionTTL(rememberMe, origin.SignedInAt)

	access, err := s.tokens.IssueAccessSince(origin, sub, u.Username, u.Role, familyID, u.MustChangePassword)
	if err != nil {
		return nil, err
	}
	refresh, err := s.tokens.IssueRefreshSince(origin, sub, u.Username, u.Role, familyID, rememberMe, refreshTTL)
	if err != nil {
		return nil, err
	}

	return &domainauth.TokenPair{AccessToken: access, RefreshToken: refresh, RefreshTTL: refreshTTL}, nil
}

// Refresh validates a refresh token and issues a rotated token pair.
// If the same token is presented twice outside the grace period, the entire
// session family is revoked to mitigate token-theft scenarios.
func (s *Service) Refresh(ctx context.Context, refreshToken string) (*domainauth.TokenPair, error) {
	claims, err := s.tokens.Admit(ctx, refreshToken)
	if err != nil {
		return nil, err
	}

	if claims.Kind != "refresh" {
		return nil, domainauth.ErrTokenInvalid
	}

	// Fast path: reject immediately if the family was already invalidated.
	revoked, err := s.refreshStore.IsFamilyRevoked(ctx, claims.FamilyID)
	if err != nil {
		return nil, err
	}
	if revoked {
		return nil, domainauth.ErrSessionInvalidated
	}

	// A token from before the sign-in time was recorded counts from its own
	// issue, so nobody is signed out by the upgrade and the limit still holds.
	signedInAt := claims.IssuedAt.Time
	if claims.SignedInAt != nil {
		signedInAt = claims.SignedInAt.Time
	}
	refreshTTL := s.sessionTTL(claims.RememberMe, signedInAt)

	// Anything that cannot be answered right now returns BEFORE the token is
	// marked as used. Otherwise the retry after a 503 would look like a stolen
	// token and end the session. A refusal, on the other hand, waits until after
	// that mark, so a stolen token is still noticed.
	u, err := s.sessionOwner(ctx, claims.Subject)
	refused := errors.Is(err, domainauth.ErrSessionInvalidated)
	if err != nil && !refused {
		return nil, err
	}

	// Record use — detect reuse.
	firstUsedAt, err := s.refreshStore.RecordFirstUse(ctx, claims.ID, s.refreshTTL)
	if err != nil {
		return nil, err
	}

	if firstUsedAt != nil {
		// Token was already used once before.
		if time.Since(*firstUsedAt) <= gracePeriod {
			// Within the grace period: likely a network retry — reject without
			// breaking the session so the original response can be retried.
			return nil, domainauth.ErrTokenInvalid
		}
		// Outside the grace period: potential token theft — revoke the family.
		if err := s.refreshStore.RevokeFamily(ctx, claims.FamilyID, s.refreshTTL); err != nil {
			return nil, fmt.Errorf("auth: revoke session family: %w", err)
		}
		return nil, domainauth.ErrSessionInvalidated
	}

	if refused || refreshTTL <= 0 {
		return nil, domainauth.ErrSessionInvalidated
	}

	origin := domainauth.SessionOrigin{SignedInAt: signedInAt, WithVortex: claims.WithVortex, PasswordVersion: claims.PasswordVersion}
	// Issue a rotated token pair preserving the same session family, sign-in
	// time and remember-me preference. MustChangePassword comes from the account
	// read above, so an admin's password reset shows in the very next refresh.
	access, err := s.tokens.IssueAccessSince(origin, claims.Subject, claims.Username, claims.Role, claims.FamilyID, u.MustChangePassword)
	if err != nil {
		return nil, err
	}
	refresh, err := s.tokens.IssueRefreshSince(origin, claims.Subject, claims.Username, claims.Role, claims.FamilyID, claims.RememberMe, refreshTTL)
	if err != nil {
		return nil, err
	}

	return &domainauth.TokenPair{AccessToken: access, RefreshToken: refresh, RefreshTTL: refreshTTL}, nil
}

// sessionOwner returns the account a session belongs to while its owner may use
// this tenant. ErrSessionInvalidated means they may not; any other error means
// that could not be found out.
func (s *Service) sessionOwner(ctx context.Context, subject string) (*userdom.User, error) {
	userID, err := uuid.Parse(subject)
	if err != nil {
		return nil, domainauth.ErrSessionInvalidated
	}
	u, err := s.users.FindByID(ctx, userID)
	if errors.Is(err, userdom.ErrNotFound) {
		return nil, domainauth.ErrSessionInvalidated
	}
	if err != nil {
		return nil, fmt.Errorf("auth: refresh: read account: %w", err)
	}
	if s.membership == nil {
		return u, nil
	}
	err = s.membership.Check(ctx, u)
	if errors.Is(err, domainauth.ErrNotMember) {
		return nil, domainauth.ErrSessionInvalidated
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// Logout revokes the entire token family so all in-flight refresh tokens for
// this session are immediately invalidated.
func (s *Service) Logout(ctx context.Context, familyID string) error {
	if familyID == "" {
		return nil
	}
	return s.refreshStore.RevokeFamily(ctx, familyID, s.refreshTTL)
}
