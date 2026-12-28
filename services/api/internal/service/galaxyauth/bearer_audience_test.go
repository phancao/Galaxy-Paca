package galaxyauth

import (
	"context"
	"net/http"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

// PACA-2: an authenticator with no audience must refuse every token rather
// than skip the aud check.
func TestBearerWithoutAudienceFailsClosed(t *testing.T) {
	for _, configured := range []string{"", "   "} {
		auth, store, sign := newBearerFixture(t)
		auth.WithResourceAudience(configured)
		seedUser(store, "cao-sub")

		for name, aud := range map[string]any{
			"named audience": "some-other-service",
			"empty audience": "",
			"no audience":    nil,
		} {
			token := sign(jwt.MapClaims{"sub": "cao-sub", "aud": aud})
			if _, _, err := auth.AuthenticateBearer(context.Background(), token, http.MethodGet); err == nil {
				t.Errorf("configured %q, token with %s: expected rejection", configured, name)
			}
		}
	}
}

// With an audience configured, a token that names none is refused too.
func TestBearerRejectsTokenWithoutAudience(t *testing.T) {
	auth, store, sign := newBearerFixture(t)
	auth.WithResourceAudience("paca-api")
	seedUser(store, "cao-sub")

	token := sign(jwt.MapClaims{"sub": "cao-sub", "aud": nil})
	if _, _, err := auth.AuthenticateBearer(context.Background(), token, http.MethodGet); err == nil {
		t.Fatal("expected token without an audience to be rejected")
	}
}
