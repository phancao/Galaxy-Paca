package bootstrap

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	apikeydom "github.com/Paca-AI/api/internal/domain/apikey"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/database"
	"github.com/Paca-AI/api/internal/platform/oidc"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
	"github.com/Paca-AI/api/internal/service/galaxyauth"
	httpmw "github.com/Paca-AI/api/internal/transport/http/middleware"
)

// A two-tenant deployment with the REAL multiplexer, middleware, session
// manager and trusted-issuer authenticator; only storage is in memory. One
// person has an account in both tenants, so "the account exists" never hides a
// tenant that was not checked.

const (
	sourcePerson   = "vortex-person"
	sourceAudience = "https://portal.example/paca-mcp"
	sourceSecret   = "one-secret-shared-by-every-tenant"
)

// served is what a request came out as.
type served struct {
	Graph string `json:"graph"` // tenant graph whose handler answered
	RunAs string `json:"run_as"`
	User  string `json:"user"` // authenticated local user, "" on public routes
}

type sourceWorld struct {
	mux     *tenantMux
	issue   func(jwt.MapClaims) string // signed by the trusted issuer
	reached []string                   // graphs a request entered, authenticated or not
	users   map[string]uuid.UUID       // tenant -> the person's local id
	keys    map[string]string          // tenant -> an API key of the person
}

func newSourceWorld(t *testing.T) *sourceWorld {
	t.Helper()
	w := &sourceWorld{
		users: map[string]uuid.UUID{"galaxy": uuid.New(), "kiemthu": uuid.New()},
		keys:  map[string]string{"galaxy": "paca_1e9ac1", "kiemthu": "paca_kiemthu_abc123"},
	}
	provider, issue := trustedIssuerFixture(t)
	w.issue = issue
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	byCode := map[string]*tenantApp{}
	for code := range w.users {
		byCode[code] = w.graph(code, provider, log)
	}
	w.mux = newTenantMux(byCode["galaxy"], byCode, tenantResolver{
		session:  jwttoken.New(sourceSecret, time.Hour, 24*time.Hour),
		platform: provider,
		audience: sourceAudience,
	}, log)
	return w
}

// sessionManager is the session manager bootstrap gives a tenant.
func sessionManager(code string) *jwttoken.Manager {
	return jwttoken.New(sourceSecret, time.Hour, 24*time.Hour).ForTenant(code)
}

func (s *sourceWorld) graph(code string, provider *oidc.Provider, log *slog.Logger) *tenantApp {
	tm := sessionManager(code)
	bearer := galaxyauth.NewBearerAuthenticator(provider, accountStore{sourcePerson: s.users[code]}, log).
		WithTenant(code).
		WithResourceAudience(sourceAudience)

	answer := func(w http.ResponseWriter, r *http.Request) {
		out := served{Graph: code}
		out.RunAs, _ = database.TenantFrom(r.Context())
		if c := httpmw.ClaimsFrom(r); c != nil {
			out.User = c.Subject
		}
		_ = json.NewEncoder(w).Encode(out)
	}

	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			s.reached = append(s.reached, code)
			next.ServeHTTP(w, req)
		})
	})
	r.Use(httpmw.GalaxyBearer(bearer, code, log))
	r.Get("/api/v1/auth/config", answer)
	r.Post("/api/v1/auth/login", answer)
	r.Get("/api/v1/auth/oidc/callback", answer)
	r.Post("/api/v1/auth/refresh", func(w http.ResponseWriter, req *http.Request) {
		c, err := req.Cookie("refresh_token")
		if err != nil {
			http.Error(w, "missing refresh token", http.StatusUnauthorized)
			return
		}
		if _, err := tm.Verify(c.Value); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		answer(w, req)
	})
	r.With(httpmw.Authn(tm, keyStore{s.keys[code]: s.users[code]})).Get("/api/v1/projects", answer)
	return &tenantApp{code: code, handler: r}
}

// send runs one request and decodes what served it (zero when refused).
func (s *sourceWorld) send(t *testing.T, method, path string, prep func(*http.Request)) (*httptest.ResponseRecorder, served) {
	t.Helper()
	s.reached = nil
	r := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	prep(r)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, r)
	var out served
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("answer is not JSON: %v (%s)", err, rec.Body.String())
		}
	}
	return rec, out
}

type accountStore map[string]uuid.UUID

func (a accountStore) FindByOIDCSub(_ context.Context, sub string) (*userdom.User, error) {
	if id, ok := a[sub]; ok {
		return &userdom.User{ID: id, Username: "person", Role: userdom.RoleUser}, nil
	}
	return nil, userdom.ErrNotFound
}

type keyStore map[string]uuid.UUID

func (k keyStore) Authenticate(_ context.Context, raw string) (*apikeydom.APIKey, error) {
	if id, ok := k[raw]; ok {
		return &apikeydom.APIKey{UserID: id}, nil
	}
	return nil, apikeydom.ErrNotFound
}

// sessionToken signs a session of this deployment for the person, naming
// tenant (or none).
func (s *sourceWorld) sessionToken(t *testing.T, tenant string) string {
	t.Helper()
	tok, err := sessionManager(tenant).IssueAccess(s.users[tenant].String(), "person", "USER", "fam", false)
	if err != nil {
		t.Fatalf("issue session: %v", err)
	}
	return tok
}

func refreshToken(t *testing.T, tenant string) string {
	t.Helper()
	tok, err := sessionManager(tenant).IssueRefresh(uuid.NewString(), "person", "USER", "fam")
	if err != nil {
		t.Fatalf("issue refresh: %v", err)
	}
	return tok
}

// unverifiable is a well-formed session naming tenant whose signature nobody
// here made.
func unverifiable(t *testing.T, tenant string) string {
	t.Helper()
	tok, err := jwttoken.New("some-other-secret", time.Hour, time.Hour).ForTenant(tenant).
		IssueAccess(uuid.NewString(), "person", "USER", "fam", false)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	return tok
}

func cookie(r *http.Request, name, value string) { r.AddCookie(&http.Cookie{Name: name, Value: value}) }
func bearer(r *http.Request, token string)       { r.Header.Set("Authorization", "Bearer "+token) }

func trustedIssuerFixture(t *testing.T) (*oidc.Provider, func(jwt.MapClaims) string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	const kid = "k1"
	var issuer string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "jwks_uri": issuer + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	issuer = srv.URL
	return oidc.NewProvider(issuer), func(c jwt.MapClaims) string {
		claims := jwt.MapClaims{
			"iss": issuer, "aud": sourceAudience, "sub": sourcePerson,
			"exp": time.Now().Add(time.Hour).Unix(),
		}
		for k, v := range c {
			claims[k] = v
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = kid
		signed, err := tok.SignedString(key)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		return signed
	}
}
