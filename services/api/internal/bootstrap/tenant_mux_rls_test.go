package bootstrap

import (
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Paca-AI/api/internal/platform/database"
)

// SPA-14150: the tenant every statement of a request runs as is the effective
// tenant of the credential it carries — never the graph's when the two differ.

func fakeJWT(payload string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(payload)) + ".sig"
}

func recordingApp(code string, got *[2]string) *tenantApp {
	return &tenantApp{code: code, handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t, _ := database.TenantFrom(r.Context())
		*got = [2]string{code, t}
	})}
}

func TestMuxBindsTheCredentialsTenantForTheDatabase(t *testing.T) {
	var got [2]string
	galaxy := recordingApp("galaxy", &got)
	kiemthu := recordingApp("kiemthu", &got)
	m := newTenantMux(galaxy, map[string]*tenantApp{"galaxy": galaxy, "kiemthu": kiemthu},
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	cases := []struct {
		name            string
		prep            func(r *http.Request)
		graph, bindsTen string
	}{
		{"bearer tenant", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+fakeJWT(`{"tenant":"kiemthu"}`))
		}, "kiemthu", "kiemthu"},
		{"act_as_tenant wins", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+fakeJWT(`{"tenant":"galaxy","act_as_tenant":" KiemThu "}`))
		}, "kiemthu", "kiemthu"},
		{"session cookie", func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "access_token", Value: fakeJWT(`{"tenant":"kiemthu"}`)})
		}, "kiemthu", "kiemthu"},
		{"tenant api key", func(r *http.Request) {
			r.Header.Set("X-API-Key", "paca_kiemthu_abc123")
		}, "kiemthu", "kiemthu"},
		{"no credential runs as the graph", func(*http.Request) {}, "galaxy", "galaxy"},
		{"legacy key runs as the primary", func(r *http.Request) {
			r.Header.Set("X-API-Key", "paca_abc123")
		}, "galaxy", "galaxy"},
		// A tenant this process does not serve lands on the primary graph —
		// and is bound to ITS OWN tenant there, so it reads none of the
		// primary's rows even before the graph's 401.
		{"unserved tenant reads nothing of the primary", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+fakeJWT(`{"tenant":"zeta"}`))
		}, "galaxy", "zeta"},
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

func TestMuxBindsTheNamelessTenantKey(t *testing.T) {
	var got [2]string
	only := recordingApp("", &got)
	m := newTenantMux(only, map[string]*tenantApp{"": only}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/projects", nil))
	if got[1] != database.NamelessTenant {
		t.Fatalf("nameless deployment bound %q, want %q", got[1], database.NamelessTenant)
	}
}
