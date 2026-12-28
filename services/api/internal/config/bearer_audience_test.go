package config

import (
	"strings"
	"testing"
)

// PACA-2: with trusted-issuer bearer auth on, an audience is mandatory — set
// explicitly, or derived from this estate's portal origin. Neither = no boot.
func TestLoad_BearerAudience(t *testing.T) {
	const issuer = "http://vortex-identity:8086"
	cases := []struct {
		name     string
		issuer   string
		audience string
		origin   string
		dockSrc  string
		want     string
		wantErr  bool
	}{
		{name: "bearer auth off needs no audience"},
		{name: "no audience and no portal origin refuses to start", issuer: issuer, wantErr: true},
		{name: "blank audience counts as unset", issuer: issuer, audience: "   ", wantErr: true},
		{name: "relative dock URL names no origin", issuer: issuer, dockSrc: "/dock.js", wantErr: true},
		{name: "origin without a scheme is not usable", issuer: issuer, origin: "portal.example", wantErr: true},
		{name: "explicit audience wins", issuer: issuer, audience: " paca-custom ", origin: "https://portal.example", want: "paca-custom"},
		{name: "derived from the portal origin", issuer: issuer, origin: "https://portal.example/", want: "https://portal.example/paca-mcp"},
		{name: "derived from the dock origin", issuer: issuer, dockSrc: "https://portal.example/dock.js", want: "https://portal.example/paca-mcp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setMinimalEnv(t)
			t.Setenv("GALAXY_TRUSTED_ISSUER", tc.issuer)
			t.Setenv("GALAXY_BEARER_AUDIENCE", tc.audience)
			t.Setenv("GALAXY_PORTAL_ORIGIN", tc.origin)
			t.Setenv("GALAXY_DOCK_SRC", tc.dockSrc)

			cfg, err := Load()
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "GALAXY_BEARER_AUDIENCE") {
					t.Fatalf("expected a startup error naming GALAXY_BEARER_AUDIENCE, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := cfg.Security.GalaxyBearerAudience; got != tc.want {
				t.Fatalf("audience = %q, want %q", got, tc.want)
			}
		})
	}
}
