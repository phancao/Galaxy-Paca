package middleware

// SPA-18987: "Identity did not answer" is neither a refusal nor a visitor.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
)

func TestAPIKey_MembershipAnswers(t *testing.T) {
	tm := newTestTokenManager()
	cases := []struct {
		name               string
		err                error
		required, optional int
		code               string
	}{
		{"identity silent", domainauth.ErrMembershipUnavailable, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "AUTH_MEMBERSHIP_UNAVAILABLE"},
		{"not a member", domainauth.ErrNotMember, http.StatusUnauthorized, http.StatusOK, "AUTH_TOKEN_INVALID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := &stubAPIKeyAuth{err: tc.err}
			for route, c := range map[string]struct {
				handler http.Handler
				want    int
			}{
				"required": {Authn(tm, auth)(http.HandlerFunc(okHandler)), tc.required},
				"optional": {OptionalAuthn(tm, auth)(http.HandlerFunc(okHandler)), tc.optional},
			} {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
				req.Header.Set("X-API-Key", "paca_key")
				w := httptest.NewRecorder()
				c.handler.ServeHTTP(w, req)
				if w.Code != c.want {
					t.Errorf("%s: %d, want %d", route, w.Code, c.want)
				}
				if c.want != http.StatusOK && !strings.Contains(w.Body.String(), tc.code) {
					t.Errorf("%s: %s, want %s", route, w.Body.String(), tc.code)
				}
			}
		})
	}
}

func TestGalaxyBearer_MembershipAnswers(t *testing.T) {
	token := signTestRS256(t, jwt.MapClaims{"sub": "person"})
	for _, tc := range []struct {
		err  error
		want int
		code string
	}{
		{domainauth.ErrMembershipUnavailable, http.StatusServiceUnavailable, "AUTH_MEMBERSHIP_UNAVAILABLE"},
		{domainauth.ErrNotMember, http.StatusUnauthorized, "AUTH_TOKEN_INVALID"},
	} {
		auth := &stubGalaxyBearerAuth{err: fmt.Errorf("resolve: %w", tc.err)}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		GalaxyBearer(auth, "galaxy", discardLogger())(http.HandlerFunc(okHandler)).ServeHTTP(w, req)
		if w.Code != tc.want || !strings.Contains(w.Body.String(), tc.code) {
			t.Errorf("%v: %d %s", tc.err, w.Code, w.Body.String())
		}
	}
}
