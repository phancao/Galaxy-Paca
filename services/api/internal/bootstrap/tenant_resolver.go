package bootstrap

import (
	"context"
	"net/http"
	"strings"

	"github.com/golang-jwt/jwt/v5"

	"github.com/Paca-AI/api/internal/apierr"
	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	"github.com/Paca-AI/api/internal/platform/credential"
)

// sessionVerifier checks that this API signed a session token and that it is
// still in date. Implemented by *jwttoken.Manager.
type sessionVerifier interface {
	VerifySignature(token string) (*domainauth.Claims, error)
}

// platformVerifier checks a trusted-issuer token: signature, iss, exp, aud.
// Implemented by *oidc.Provider.
type platformVerifier interface {
	VerifyToken(ctx context.Context, rawToken, expectedAudience string) (jwt.MapClaims, error)
}

// tenantResolver decides which tenant a request belongs to (SPA-18220):
//
//  1. from the credential the request authenticates with, and no other;
//  2. only once that credential's signature has been checked;
//  3. refusing the request when any other credential on it names a different
//     tenant.
//
// The zero value verifies nothing, so every token stays unverified and no
// request reaches a tenant through one.
type tenantResolver struct {
	session  sessionVerifier
	platform platformVerifier // nil: trusted-issuer tokens are not accepted
	audience string           // aud enforced on platform tokens; required (PACA-2)
}

// resolution is what a request's credentials say about its tenant.
type resolution struct {
	// tenant is the tenant the request belongs to, "" when a verified token
	// names none. Meaningful only when decided.
	tenant  string
	decided bool
	// proven is set when the credential's signature was verified. An API key
	// decides without proof: the tenant it names looks it up afterwards.
	proven bool
	// narrowTo is set when the request carries a token that did not verify:
	// the tenant that token claims. It never picks a graph — the request goes
	// to the primary, whose authentication refuses it — it only keeps the
	// primary's rows out of reach until then.
	narrowTo string
}

const (
	authRefreshPath = "/api/v1/auth/refresh"
	refreshCookie   = "refresh_token"
)

// entryPaths take no identity from the session a browser happens to hold: the
// login proves the person another way (password, or the issuer's id_token), the
// webhook by its HMAC, and the rest answer everyone alike. A leftover cookie
// must not decide which tenant they run in, nor get them refused.
var entryPaths = map[string]bool{
	"/api/healthz":               true,
	"/api/v1/auth/login":         true,
	"/api/v1/auth/config":        true,
	"/api/v1/auth/oidc/login":    true,
	"/api/v1/auth/oidc/callback": true,
	"/api/v1/nexus/webhook":      true,
}

// credentials lists what r presents, the authenticating credential first.
func (t tenantResolver) credentials(r *http.Request) []credential.Credential {
	if entryPaths[r.URL.Path] {
		return nil
	}
	presented := credential.Presented(r, t.platform != nil)
	if r.URL.Path == authRefreshPath {
		// The rotation endpoint reads its own cookie and nothing else.
		if c, err := r.Cookie(refreshCookie); err == nil && c.Value != "" {
			refresh := credential.Credential{Kind: credential.Session, Raw: c.Value}
			return append([]credential.Credential{refresh}, presented...)
		}
	}
	return presented
}

// resolve reads the tenant r belongs to. An error is a refusal to send back.
func (t tenantResolver) resolve(r *http.Request) (resolution, error) {
	creds := t.credentials(r)
	if len(creds) == 0 {
		return resolution{}, nil
	}

	tenant, verified := t.tenantOf(r.Context(), creds[0])

	// Every credential that names a tenant must name the same one. The others
	// need no verification for this: disagreeing can only refuse the request.
	agreed := tenant
	for _, c := range creds[1:] {
		other := claimedTenant(c)
		switch {
		case other == "":
		case agreed == "":
			agreed = other
		case other != agreed:
			return resolution{}, apierr.New(apierr.CodeTenantMismatch,
				"this request carries credentials of two different tenants; send only one")
		}
	}

	if creds[0].Kind == credential.APIKey {
		// A key naming no tenant predates tenants and is the primary's.
		return resolution{tenant: tenant, decided: tenant != ""}, nil
	}
	if !verified {
		return resolution{narrowTo: tenant}, nil
	}
	return resolution{tenant: tenant, decided: true, proven: true}, nil
}

// tenantOf returns the tenant c names and whether c's signature proved it.
func (t tenantResolver) tenantOf(ctx context.Context, c credential.Credential) (string, bool) {
	switch c.Kind {
	case credential.Session:
		if t.session != nil {
			if claims, err := t.session.VerifySignature(c.Raw); err == nil {
				return strings.ToLower(strings.TrimSpace(claims.Tenant)), true
			}
		}
	case credential.Platform:
		if t.platform != nil && t.audience != "" {
			if claims, err := t.platform.VerifyToken(ctx, c.Raw, t.audience); err == nil {
				return credential.EffectiveTenant(claims), true
			}
		}
	case credential.APIKey:
		// Proven by the hash lookup in the tenant it names.
	}
	return claimedTenant(c), false
}

func claimedTenant(c credential.Credential) string {
	if c.Kind == credential.APIKey {
		return credential.APIKeyTenant(c.Raw)
	}
	return credential.ClaimedTenant(c.Raw)
}
