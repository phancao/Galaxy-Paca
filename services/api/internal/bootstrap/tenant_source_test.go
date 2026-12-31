package bootstrap

import (
	"net/http"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

// SPA-18220: the tenant and the user of a request come from one verified
// source, and that source's tenant is the one served.

const protectedPath = "/api/v1/projects"

// Control: a credential of the right tenant still gets in, through every door.
func TestTenantSource_RightTenantIsServed(t *testing.T) {
	w := newSourceWorld(t)
	cases := []struct {
		name   string
		tenant string
		prep   func(*http.Request)
	}{
		{"browser session cookie", "kiemthu", func(r *http.Request) {
			cookie(r, "access_token", w.sessionToken(t, "kiemthu"))
		}},
		{"browser session cookie of the primary", "galaxy", func(r *http.Request) {
			cookie(r, "access_token", w.sessionToken(t, "galaxy"))
		}},
		{"session as a bearer, the way realtime presents it", "kiemthu", func(r *http.Request) {
			bearer(r, w.sessionToken(t, "kiemthu"))
		}},
		{"platform token, tenant", "kiemthu", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"tenant": "kiemthu"}))
		}},
		{"platform token, act_as_tenant wins over tenant", "kiemthu", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"tenant": "galaxy", "act_as_tenant": " KiemThu "}))
		}},
		{"platform token acting for a person", "kiemthu", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"sub": "service", "act_as": sourcePerson, "act_as_tenant": "kiemthu"}))
		}},
		{"extra space after the bearer scheme", "kiemthu", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer  "+w.issue(jwt.MapClaims{"tenant": "kiemthu"}))
		}},
		{"API key naming its tenant", "kiemthu", func(r *http.Request) {
			r.Header.Set("X-API-Key", w.keys["kiemthu"])
		}},
		{"API key in Authorization", "kiemthu", func(r *http.Request) {
			r.Header.Set("Authorization", "ApiKey "+w.keys["kiemthu"])
		}},
		{"API key from before tenants belongs to the primary", "galaxy", func(r *http.Request) {
			r.Header.Set("X-API-Key", w.keys["galaxy"])
		}},
		{"two credentials of the same tenant", "kiemthu", func(r *http.Request) {
			cookie(r, "access_token", w.sessionToken(t, "kiemthu"))
			bearer(r, w.issue(jwt.MapClaims{"tenant": "kiemthu"}))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec, got := w.send(t, http.MethodGet, protectedPath, c.prep)
			want := served{Graph: c.tenant, RunAs: c.tenant, User: w.users[c.tenant].String()}
			if rec.Code != http.StatusOK || got != want {
				t.Fatalf("got %d %+v (%s), want %+v", rec.Code, got, rec.Body.String(), want)
			}
		})
	}
}

// refusal cases: the request is answered with code and enters no tenant.
type refusal struct {
	name string
	code string
	prep func(*http.Request)
}

func assertRefused(t *testing.T, w *sourceWorld, method, path string, cases []refusal) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec, _ := w.send(t, method, path, c.prep)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("got %d (%s), want 401", rec.Code, rec.Body.String())
			}
			if got := errCode(t, rec); got != c.code {
				t.Errorf("error code %q, want %q", got, c.code)
			}
			if len(w.reached) != 0 {
				t.Errorf("the request entered tenant %v, want none", w.reached)
			}
		})
	}
}

// Rule 1: two sources naming two tenants are refused, whichever is preferred
// and whether or not the other one would verify.
func TestTenantSource_TwoTenantsAreRefused(t *testing.T) {
	w := newSourceWorld(t)
	assertRefused(t, w, http.MethodGet, protectedPath, []refusal{
		{"platform token and session cookie", "AUTH_TENANT_MISMATCH", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"tenant": "galaxy"}))
			cookie(r, "access_token", w.sessionToken(t, "kiemthu"))
		}},
		{"platform token and unverifiable cookie", "AUTH_TENANT_MISMATCH", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"tenant": "galaxy"}))
			cookie(r, "access_token", unverifiable(t, "kiemthu"))
		}},
		{"session cookie and session bearer", "AUTH_TENANT_MISMATCH", func(r *http.Request) {
			cookie(r, "access_token", w.sessionToken(t, "kiemthu"))
			bearer(r, w.sessionToken(t, "galaxy"))
		}},
		{"session cookie and API key", "AUTH_TENANT_MISMATCH", func(r *http.Request) {
			cookie(r, "access_token", w.sessionToken(t, "galaxy"))
			r.Header.Set("X-API-Key", w.keys["kiemthu"])
		}},
		{"platform token and API key", "AUTH_TENANT_MISMATCH", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"tenant": "galaxy"}))
			r.Header.Set("X-API-Key", w.keys["kiemthu"])
		}},
	})
}

// Rule 2: a token whose signature does not verify picks no tenant.
func TestTenantSource_UnverifiedTokenPicksNoTenant(t *testing.T) {
	w := newSourceWorld(t)
	cases := []struct {
		name string
		prep func(*http.Request)
	}{
		{"session cookie", func(r *http.Request) {
			cookie(r, "access_token", unverifiable(t, "kiemthu"))
		}},
		{"session bearer", func(r *http.Request) {
			bearer(r, unverifiable(t, "kiemthu"))
		}},
		{"platform token for another audience", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"tenant": "kiemthu", "aud": "another-service"}))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec, _ := w.send(t, http.MethodGet, protectedPath, c.prep)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("got %d (%s), want 401", rec.Code, rec.Body.String())
			}
			for _, graph := range w.reached {
				if graph == "kiemthu" {
					t.Fatal("an unverified token chose the tenant that handled the request")
				}
			}
		})
	}
}

// Rule 3: a verified token that names no tenant is refused, even though the
// person has an account in the primary.
func TestTenantSource_TokenWithoutTenantIsRefused(t *testing.T) {
	w := newSourceWorld(t)
	assertRefused(t, w, http.MethodGet, protectedPath, []refusal{
		{"platform token", "AUTH_TENANT_REQUIRED", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{}))
		}},
		{"blank tenant", "AUTH_TENANT_REQUIRED", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"tenant": "  ", "act_as_tenant": ""}))
		}},
		{"home tenant is not the acting tenant", "AUTH_TENANT_REQUIRED", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"primary_org_id": "galaxy"}))
		}},
		{"session", "AUTH_TENANT_REQUIRED", func(r *http.Request) {
			cookie(r, "access_token", w.sessionToken(t, ""))
		}},
	})
}

// Rule 4: a tenant this deployment does not serve gets its own error and never
// the primary.
func TestTenantSource_UnservedTenantIsRefused(t *testing.T) {
	w := newSourceWorld(t)
	assertRefused(t, w, http.MethodGet, protectedPath, []refusal{
		{"platform token", "AUTH_TENANT_NOT_SERVED", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"tenant": "zeta"}))
		}},
		{"platform token acting in it", "AUTH_TENANT_NOT_SERVED", func(r *http.Request) {
			bearer(r, w.issue(jwt.MapClaims{"tenant": "galaxy", "act_as_tenant": "zeta"}))
		}},
		{"session", "AUTH_TENANT_NOT_SERVED", func(r *http.Request) {
			cookie(r, "access_token", w.sessionToken(t, "zeta"))
		}},
		{"API key", "AUTH_TENANT_NOT_SERVED", func(r *http.Request) {
			r.Header.Set("X-API-Key", "paca_zeta_abc123")
		}},
	})
}

// The login and the public routes read no session: a leftover cookie neither
// moves them to another tenant nor gets them refused.
func TestTenantSource_EntryRoutesIgnoreTheSession(t *testing.T) {
	w := newSourceWorld(t)
	routes := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/auth/config"},
		{http.MethodPost, "/api/v1/auth/login"},
		{http.MethodGet, "/api/v1/auth/oidc/callback"},
	}
	leftovers := map[string]func(*http.Request){
		"no cookie":                   func(*http.Request) {},
		"cookie of another tenant":    func(r *http.Request) { cookie(r, "access_token", w.sessionToken(t, "kiemthu")) },
		"cookie of unserved tenant":   func(r *http.Request) { cookie(r, "access_token", w.sessionToken(t, "zeta")) },
		"cookie that does not verify": func(r *http.Request) { cookie(r, "access_token", unverifiable(t, "kiemthu")) },
	}
	for _, route := range routes {
		for name, prep := range leftovers {
			t.Run(route.path+" with "+name, func(t *testing.T) {
				rec, got := w.send(t, route.method, route.path, prep)
				if want := (served{Graph: "galaxy", RunAs: "galaxy"}); rec.Code != http.StatusOK || got != want {
					t.Fatalf("got %d %+v, want %+v", rec.Code, got, want)
				}
			})
		}
	}
}

// Rotation authenticates with the refresh cookie, so that is what places it.
func TestTenantSource_RefreshFollowsTheRefreshCookie(t *testing.T) {
	w := newSourceWorld(t)
	const path = "/api/v1/auth/refresh"

	rec, got := w.send(t, http.MethodPost, path, func(r *http.Request) {
		cookie(r, "refresh_token", refreshToken(t, "kiemthu"))
	})
	if want := (served{Graph: "kiemthu", RunAs: "kiemthu"}); rec.Code != http.StatusOK || got != want {
		t.Fatalf("got %d %+v (%s), want %+v", rec.Code, got, rec.Body.String(), want)
	}

	assertRefused(t, w, http.MethodPost, path, []refusal{
		{"refresh and access cookies of two tenants", "AUTH_TENANT_MISMATCH", func(r *http.Request) {
			cookie(r, "refresh_token", refreshToken(t, "kiemthu"))
			cookie(r, "access_token", w.sessionToken(t, "galaxy"))
		}},
		{"refresh cookie of an unserved tenant", "AUTH_TENANT_NOT_SERVED", func(r *http.Request) {
			cookie(r, "refresh_token", refreshToken(t, "zeta"))
		}},
	})
}
