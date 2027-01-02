// Package jwttoken signs and verifies HS256 JWTs using golang-jwt/jwt.
package jwttoken

import (
	"context"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
)

// Manager handles JWT creation and verification.
type Manager struct {
	secret     []byte
	accessTTL  time.Duration
	refreshTTL time.Duration
	tenant     string
	endings    SessionEndings
}

// SessionEndings tells when the sessions of an account were all ended, or the
// zero time if they never were.
type SessionEndings interface {
	SessionsEndedAt(ctx context.Context, subject string) (time.Time, error)
}

// New returns a Manager configured with the given secret and token lifetimes.
func New(secret string, accessTTL, refreshTTL time.Duration) *Manager {
	return &Manager{
		secret:     []byte(secret),
		accessTTL:  accessTTL,
		refreshTTL: refreshTTL,
	}
}

// ForTenant returns a copy of the Manager that stamps `tenant` on every token
// it signs and REFUSES every token naming a different one.
//
// The tenant lives on the Manager rather than in each Issue… call because a
// tenant is not something a caller should be able to choose: there is exactly
// one right answer per dependency graph, and threading it through twenty call
// sites is twenty chances to pass the wrong one. Here it cannot be passed at
// all, only configured once, next to the secret it is verified with.
//
// One process, one signing secret, several tenants — so refusing on the way
// IN is what keeps a session from crossing over. Signing alone would not:
// every tenant's tokens verify against the same key.
func (m *Manager) ForTenant(tenant string) *Manager {
	c := *m
	c.tenant = tenant
	return &c
}

// WithSessionEndings returns a copy of the Manager whose Admit refuses the
// sessions that were ended.
func (m *Manager) WithSessionEndings(e SessionEndings) *Manager {
	c := *m
	c.endings = e
	return &c
}

// Tenant reports which tenant this Manager signs and accepts tokens for.
func (m *Manager) Tenant() string { return m.tenant }

// IssueAccess creates a signed access token for the given claims subject.
func (m *Manager) IssueAccess(sub, username, role, familyID string, mustChangePassword bool) (string, error) {
	return m.sign(sub, username, role, familyID, m.accessTTL, "access", false, mustChangePassword, nil)
}

// IssueAccessSince is IssueAccess for a session that began at signedInAt, which
// the token then carries.
func (m *Manager) IssueAccessSince(signedInAt time.Time, sub, username, role, familyID string, mustChangePassword bool) (string, error) {
	return m.sign(sub, username, role, familyID, m.accessTTL, "access", false, mustChangePassword, jwt.NewNumericDate(signedInAt))
}

// IssueRefresh creates a signed refresh token with the Manager's default TTL.
// The session is treated as persistent (rememberMe=true).
func (m *Manager) IssueRefresh(sub, username, role, familyID string) (string, error) {
	return m.sign(sub, username, role, familyID, m.refreshTTL, "refresh", true, false, nil)
}

// IssueRefreshWithTTL creates a signed refresh token with an explicit TTL and
// rememberMe flag. Use this instead of IssueRefresh when the caller needs to
// honour the user's "remember me" preference.
func (m *Manager) IssueRefreshWithTTL(sub, username, role, familyID string, rememberMe bool, ttl time.Duration) (string, error) {
	return m.sign(sub, username, role, familyID, ttl, "refresh", rememberMe, false, nil)
}

// IssueRefreshSince is IssueRefreshWithTTL for a session that began at
// signedInAt, which the token then carries.
func (m *Manager) IssueRefreshSince(signedInAt time.Time, sub, username, role, familyID string, rememberMe bool, ttl time.Duration) (string, error) {
	return m.sign(sub, username, role, familyID, ttl, "refresh", rememberMe, false, jwt.NewNumericDate(signedInAt))
}

func (m *Manager) sign(sub, username, role, familyID string, ttl time.Duration, kind string, rememberMe bool, mustChangePassword bool, signedInAt *jwt.NumericDate) (string, error) {
	now := time.Now()
	claims := domainauth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   sub,
			ID:        uuid.NewString(),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
		Username:           username,
		Role:               role,
		Kind:               kind,
		FamilyID:           familyID,
		RememberMe:         rememberMe,
		SignedInAt:         signedInAt,
		MustChangePassword: mustChangePassword,
		Tenant:             m.tenant,
	}

	t := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := t.SignedString(m.secret)
	if err != nil {
		return "", fmt.Errorf("token: sign: %w", err)
	}
	return signed, nil
}

// VerifySignature checks that this process signed the token and that it is in
// date. It says nothing about WHOSE tenant the token belongs to: read
// Claims.Tenant to learn which tenant to ask, and let that tenant's own
// Manager.Verify admit it.
func (m *Manager) VerifySignature(tokenStr string) (*domainauth.Claims, error) {
	t, err := jwt.ParseWithClaims(tokenStr, &domainauth.Claims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("token: unexpected signing method: %v", t.Header["alg"])
		}
		return m.secret, nil
	})
	if err != nil {
		return nil, fmt.Errorf("token: verify: %w", err)
	}

	claims, ok := t.Claims.(*domainauth.Claims)
	if !ok || !t.Valid {
		return nil, fmt.Errorf("token: invalid claims")
	}
	return claims, nil
}

// Verify parses and validates a token of THIS Manager's tenant, returning its
// claims.
func (m *Manager) Verify(tokenStr string) (*domainauth.Claims, error) {
	claims, err := m.VerifySignature(tokenStr)
	if err != nil {
		return nil, err
	}

	// A valid signature says the token is ours; it does not say it is THIS
	// tenant's. All tenants in a process share one secret, so a session from
	// another workspace verifies perfectly and would otherwise be admitted
	// into a database it has no business in.
	//
	// A token naming NO tenant is refused by every named tenant (SPA-18220).
	// Such tokens predate the claim (07/09/2026) and have long outlived the
	// refresh lifetime. Only a Manager that was never given a tenant — the
	// single nameless tenant of a deployment without SSO — signs no claim and
	// accepts none.
	if claims.Tenant == "" && m.tenant != "" {
		return nil, fmt.Errorf("token: names no tenant, presented to %q", m.tenant)
	}
	if claims.Tenant != m.tenant {
		return nil, fmt.Errorf("token: minted for tenant %q, presented to %q", claims.Tenant, m.tenant)
	}

	return claims, nil
}

// Admit is Verify for a token that is being used: it also refuses one whose
// session was ended (SPA-19262). If that cannot be found out, the error is
// neither ErrTokenInvalid nor ErrSessionInvalidated, and the token must not be
// accepted.
//
// Tokens carry whole seconds, so a session that began in the very second of the
// ending is refused too.
func (m *Manager) Admit(ctx context.Context, tokenStr string) (*domainauth.Claims, error) {
	claims, err := m.Verify(tokenStr)
	if err != nil {
		return nil, domainauth.ErrTokenInvalid
	}
	if m.endings == nil {
		return claims, nil
	}
	ended, err := m.endings.SessionsEndedAt(ctx, claims.Subject)
	if err != nil {
		return nil, fmt.Errorf("token: was the session ended: %w", err)
	}
	if ended.IsZero() {
		return claims, nil
	}
	began := claims.SignedInAt
	if began == nil {
		began = claims.IssuedAt
	}
	if began == nil || began.Unix() <= ended.Unix() {
		return nil, domainauth.ErrSessionInvalidated
	}
	return claims, nil
}
