package config

import "testing"

// SPA-18928: either way Vortex identities reach Paca turns the rule on; a
// deployment with neither keeps editing email and oidc_sub by hand.
func TestDirectoryOwnsIdentity(t *testing.T) {
	for _, c := range []struct {
		name          string
		oidcIssuer    string
		trustedIssuer string
		want          bool
	}{
		{"no Vortex", "", "", false},
		{"browser sign-in", "https://portal.example", "", true},
		{"bearer tokens only", "", "https://portal.example", true},
		{"both", "https://portal.example", "https://portal.example", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{
				OIDC:     OIDCConfig{Issuer: c.oidcIssuer},
				Security: SecurityConfig{GalaxyTrustedIssuer: c.trustedIssuer},
			}
			if got := cfg.DirectoryOwnsIdentity(); got != c.want {
				t.Fatalf("want %v, got %v", c.want, got)
			}
		})
	}
}
