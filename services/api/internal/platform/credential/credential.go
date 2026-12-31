// Package credential is the ONE place that decides which credential a request
// authenticates with.
//
// Two parts of the API need that answer: the tenant multiplexer, to know whose
// dependency graph serves the request, and the authentication middleware, to
// know who the caller is. They must never read different credentials — a
// request whose tenant came from one source and whose user came from another
// belongs to nobody — so neither reads the headers itself (SPA-18220).
package credential

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

// Kind says how a credential is verified.
type Kind int

const (
	// Session is a JWT this API signed itself (HS256), or anything presented
	// in a session's place.
	Session Kind = iota
	// Platform is an RS256 bearer token of the trusted Vortex issuer.
	Platform
	// APIKey is an opaque key looked up by hash.
	APIKey
)

// AccessCookie is the browser session cookie.
const AccessCookie = "access_token"

// Credential is one credential found on a request.
type Credential struct {
	Kind Kind
	Raw  string
}

// Presented lists every credential r carries, in the order authentication
// prefers them: the first is the one the request authenticates with, the rest
// are ignored by authentication.
//
// platformBearer says whether trusted-issuer bearer tokens are accepted here.
// When they are not, an RS256 token is just an invalid session.
func Presented(r *http.Request, platformBearer bool) []Credential {
	var out []Credential

	scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	value = strings.TrimSpace(value)
	isBearer := strings.EqualFold(scheme, "bearer") && value != ""
	isPlatform := isBearer && platformBearer && hasJWTAlg(value, "RS256")

	if isPlatform {
		out = append(out, Credential{Kind: Platform, Raw: value})
	}
	if c, err := r.Cookie(AccessCookie); err == nil && c.Value != "" {
		out = append(out, Credential{Kind: Session, Raw: c.Value})
	}
	if isBearer && !isPlatform {
		out = append(out, Credential{Kind: Session, Raw: value})
	}
	if strings.EqualFold(scheme, "apikey") && value != "" {
		out = append(out, Credential{Kind: APIKey, Raw: value})
	}
	if v := strings.TrimSpace(r.Header.Get("X-API-Key")); v != "" {
		out = append(out, Credential{Kind: APIKey, Raw: v})
	}
	return out
}

// hasJWTAlg peeks at the (unverified) JOSE header to see which verifier a
// token belongs to. The algorithm is enforced again by that verifier.
func hasJWTAlg(rawToken, alg string) bool {
	headerSeg, _, ok := strings.Cut(rawToken, ".")
	if !ok {
		return false
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(headerSeg)
	if err != nil {
		return false
	}
	var header struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return false
	}
	return header.Alg == alg
}

// EffectiveTenant is the tenant a token acts in (ADR-058): `act_as_tenant`,
// else `tenant`, trimmed and lower-cased. Blank counts as absent, and the home
// tenant (`primary_org_id`) is never read.
func EffectiveTenant(claims map[string]any) string {
	for _, key := range []string{"act_as_tenant", "tenant"} {
		if v, ok := claims[key].(string); ok {
			if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
				return v
			}
		}
	}
	return ""
}

// ClaimedTenant is EffectiveTenant of a JWT nobody has verified. It is good
// for REFUSING a request or narrowing what it can reach, never for granting
// it a tenant. Returns "" for anything that is not a readable JWT.
func ClaimedTenant(rawToken string) string {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return EffectiveTenant(claims)
}

// APIKeyTenant reads the tenant an API key was minted for.
//
// New keys are `paca_<tenant>_<random>` — three parts. Keys minted before the
// tenant existed are `paca_<random>` — two parts — and return "": they belong
// to the primary tenant, which is where they were created and the only
// database whose rows they hash to.
//
// The name is part of what is hashed, so it needs no signature: a key whose
// tenant was edited matches no row anywhere.
//
// Counting the parts is what separates the two shapes, rather than guessing
// from the alphabet: a random hex tail is also lowercase letters and digits,
// so `paca_deadbeef…` would otherwise read as a tenant called "deadbeef".
func APIKeyTenant(key string) string {
	parts := strings.Split(key, "_")
	if len(parts) != 3 || parts[0] != "paca" || parts[1] == "" {
		return ""
	}
	code := strings.ToLower(parts[1])
	for _, c := range code {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return ""
		}
	}
	return code
}
