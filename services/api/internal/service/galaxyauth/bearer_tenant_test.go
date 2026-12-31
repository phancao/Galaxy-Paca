package galaxyauth

import (
	"context"
	"net/http"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

// SPA-18220: a verified token must act in the tenant being served, and an
// account that already exists here does not excuse it.
func TestBearerMustActInTheServedTenant(t *testing.T) {
	auth, store, sign := newBearerFixture(t)
	person := seedUser(store, "cao-sub")

	refused := map[string]jwt.MapClaims{
		"another tenant":               {"tenant": "kiemthu"},
		"acting in another tenant":     {"tenant": testTenant, "act_as_tenant": "kiemthu"},
		"no tenant":                    {"tenant": nil},
		"blank tenant":                 {"tenant": "  "},
		"home tenant only":             {"tenant": nil, "primary_org_id": testTenant},
		"acting for a person, no home": {"tenant": nil, "act_as": "cao-sub"},
	}
	for name, claims := range refused {
		claims["sub"] = "cao-sub"
		if _, _, err := auth.AuthenticateBearer(context.Background(), sign(claims), http.MethodGet); err == nil {
			t.Errorf("%s: expected rejection for an existing account", name)
		}
	}

	accepted := map[string]jwt.MapClaims{
		"tenant":                  {"tenant": testTenant},
		"tenant in another case":  {"tenant": " Galaxy "},
		"acting in this tenant":   {"tenant": "kiemthu", "act_as_tenant": testTenant},
		"blank act_as_tenant":     {"tenant": testTenant, "act_as_tenant": " "},
		"service acting for them": {"sub": "service", "act_as": "cao-sub", "act_as_tenant": testTenant},
	}
	for name, claims := range accepted {
		if _, ok := claims["sub"]; !ok {
			claims["sub"] = "cao-sub"
		}
		u, _, err := auth.AuthenticateBearer(context.Background(), sign(claims), http.MethodGet)
		if err != nil {
			t.Errorf("%s: unexpected rejection: %v", name, err)
		} else if u.ID != person.ID {
			t.Errorf("%s: resolved %v, want %v", name, u.ID, person.ID)
		}
	}
}

// Without a tenant to hold tokens against, the authenticator refuses them all.
func TestBearerWithoutTenantFailsClosed(t *testing.T) {
	auth, store, sign := newBearerFixture(t)
	auth.WithTenant("  ")
	seedUser(store, "cao-sub")

	for name, tenant := range map[string]any{"named": testTenant, "none": nil} {
		token := sign(jwt.MapClaims{"sub": "cao-sub", "tenant": tenant})
		if _, _, err := auth.AuthenticateBearer(context.Background(), token, http.MethodGet); err == nil {
			t.Errorf("token with tenant %s: expected rejection", name)
		}
	}
}
