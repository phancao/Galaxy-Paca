package bootstrap

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Paca-AI/api/internal/platform/database"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
)

// SPA-14150: every statement of a request runs as the tenant its credential
// names — never as another tenant's, even when the token behind it does not
// verify. The served cases are pinned in tenant_source_test.go; these are the
// ones where the two could differ.

func recordingApp(code string, got *[2]string) *tenantApp {
	return &tenantApp{code: code, handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t, _ := database.TenantFrom(r.Context())
		*got = [2]string{code, t}
	})}
}

func TestMuxNarrowsAnUnverifiedTokenToTheTenantItClaims(t *testing.T) {
	var got [2]string
	galaxy := recordingApp("galaxy", &got)
	kiemthu := recordingApp("kiemthu", &got)
	m := newTenantMux(galaxy, map[string]*tenantApp{"galaxy": galaxy, "kiemthu": kiemthu},
		tenantResolver{session: jwttoken.New(sourceSecret, time.Hour, time.Hour)},
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	cases := []struct {
		name            string
		prep            func(r *http.Request)
		graph, bindsTen string
	}{
		{"served tenant", func(r *http.Request) { bearer(r, unverifiable(t, "kiemthu")) }, "galaxy", "kiemthu"},
		{"unserved tenant", func(r *http.Request) { bearer(r, unverifiable(t, "zeta")) }, "galaxy", "zeta"},
		{"no credential runs as the graph", func(*http.Request) {}, "galaxy", "galaxy"},
		{"legacy key runs as the primary", func(r *http.Request) {
			r.Header.Set("X-API-Key", "paca_abc123")
		}, "galaxy", "galaxy"},
		{"a header that is no token at all", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer opaque")
		}, "galaxy", "galaxy"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got = [2]string{}
			r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/projects", nil)
			c.prep(r)
			m.ServeHTTP(httptest.NewRecorder(), r)
			if got != [2]string{c.graph, c.bindsTen} {
				t.Fatalf("served by %q bound to %q, want %q bound to %q", got[0], got[1], c.graph, c.bindsTen)
			}
		})
	}
}

// A deployment without SSO has one nameless tenant, and its sessions carry no
// tenant claim: they keep working.
func TestMuxServesTheNamelessTenant(t *testing.T) {
	var got [2]string
	only := recordingApp("", &got)
	m := newTenantMux(only, map[string]*tenantApp{"": only},
		tenantResolver{session: jwttoken.New(sourceSecret, time.Hour, time.Hour)},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	session, err := sessionManager("").IssueAccess("sub", "an", "USER", "fam", false)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	for name, prep := range map[string]func(*http.Request){
		"no credential": func(*http.Request) {},
		"session":       func(r *http.Request) { cookie(r, "access_token", session) },
	} {
		got = [2]string{}
		r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/projects", nil)
		prep(r)
		m.ServeHTTP(httptest.NewRecorder(), r)
		if got[1] != database.NamelessTenant {
			t.Fatalf("%s: nameless deployment bound %q, want %q", name, got[1], database.NamelessTenant)
		}
	}
}
