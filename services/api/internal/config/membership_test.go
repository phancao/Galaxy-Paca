package config

import (
	"strings"
	"testing"
	"time"
)

// SPA-18987: with Vortex identities every refresh and API key asks Identity, so
// a deployment that cannot ask must not start.
func TestLoad_VortexNeedsTheServiceSecret(t *testing.T) {
	for _, c := range []struct {
		name, issuer, secret, legacySecret string
		wantErr                            bool
	}{
		{name: "no Vortex"},
		{name: "Vortex without a secret", issuer: "http://vortex-identity:8086", wantErr: true},
		{name: "Vortex", issuer: "http://vortex-identity:8086", secret: "s"},
		{name: "Vortex, platform name of the secret", issuer: "http://vortex-identity:8086", legacySecret: "s"},
	} {
		t.Run(c.name, func(t *testing.T) {
			setMinimalEnv(t)
			t.Setenv("OIDC_TENANT", "galaxy")
			t.Setenv("GALAXY_BEARER_AUDIENCE", "paca-api")
			t.Setenv("GALAXY_TRUSTED_ISSUER", c.issuer)
			t.Setenv("GALAXY_INTERNAL_SERVICE_SECRET", c.secret)
			t.Setenv("INTERNAL_SERVICE_SECRET", c.legacySecret)
			_, err := Load()
			if c.wantErr != (err != nil) || (c.wantErr && !strings.Contains(err.Error(), "GALAXY_INTERNAL_SERVICE_SECRET")) {
				t.Fatalf("err = %v, want an error: %v", err, c.wantErr)
			}
		})
	}
}

func TestLoad_SessionMaxTTL(t *testing.T) {
	setMinimalEnv(t)
	cfg, err := Load()
	if err != nil || cfg.JWT.SessionMaxTTL != 30*24*time.Hour {
		t.Fatalf("default: %v", err)
	}
	t.Setenv("JWT_SESSION_MAX_TTL", "0s") // would mean "no limit"
	if _, err := Load(); err == nil {
		t.Error("a session without an end was accepted")
	}
}
