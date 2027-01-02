package config

import (
	"maps"
	"strings"
	"testing"
	"time"
)

func TestEnv(t *testing.T) {
	t.Setenv("TEST_ENV_KEY", "value")
	if got := env("TEST_ENV_KEY", "fallback"); got != "value" {
		t.Fatalf("expected %q, got %q", "value", got)
	}
	if got := env("MISSING_ENV_KEY", "fallback"); got != "fallback" {
		t.Fatalf("expected fallback, got %q", got)
	}
}

func TestRequireEnv(t *testing.T) {
	t.Setenv("REQ_KEY", "ok")
	v, err := requireEnv("REQ_KEY")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v != "ok" {
		t.Fatalf("expected %q, got %q", "ok", v)
	}

	t.Setenv("REQ_KEY_EMPTY", "")
	if _, err := requireEnv("REQ_KEY_EMPTY"); err == nil {
		t.Fatal("expected error for empty env")
	}
}

func TestParseDuration(t *testing.T) {
	d, err := parseDuration("15m")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d != 15*time.Minute {
		t.Fatalf("expected %v, got %v", 15*time.Minute, d)
	}

	if _, err := parseDuration("not-a-duration"); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestParseUint32(t *testing.T) {
	v, err := parseUint32("1024")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v != 1024 {
		t.Fatalf("expected 1024, got %d", v)
	}

	if _, err := parseUint32("not-a-uint"); err == nil {
		t.Fatal("expected parse error")
	}
	if _, err := parseUint32("-1"); err == nil {
		t.Fatal("expected parse error for negative value")
	}
}

func TestParseInt64(t *testing.T) {
	v, err := parseInt64("10485760")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v != 10485760 {
		t.Fatalf("expected 10485760, got %d", v)
	}

	if _, err := parseInt64("not-an-int"); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestLoad_Success(t *testing.T) {
	t.Setenv("ENV", "test")
	t.Setenv("PORT", "9090")
	t.Setenv("COOKIE_SECURE", "true")
	t.Setenv("JWT_SECRET", "secret")
	t.Setenv("JWT_ACCESS_TTL", "10m")
	t.Setenv("JWT_REFRESH_TTL", "48h")
	t.Setenv("JWT_REFRESH_SESSION_TTL", "12h")
	t.Setenv("DATABASE_URL", "postgres://test")
	t.Setenv("REDIS_URL", "redis://localhost:6379/0")
	t.Setenv("ADMIN_USERNAME", "admin")
	t.Setenv("ADMIN_PASSWORD", "password")
	t.Setenv("STORAGE_ACCESS_KEY_ID", "access-key")
	t.Setenv("STORAGE_SECRET_ACCESS_KEY", "secret-key")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Env != "test" {
		t.Fatalf("expected env test, got %q", cfg.Env)
	}
	if cfg.Server.Port != "9090" {
		t.Fatalf("expected port 9090, got %q", cfg.Server.Port)
	}
	if !cfg.Server.CookieSecure {
		t.Fatal("expected CookieSecure true")
	}
	if cfg.JWT.AccessTTL != 10*time.Minute {
		t.Fatalf("unexpected AccessTTL: %v", cfg.JWT.AccessTTL)
	}
	if cfg.JWT.RefreshTTL != 48*time.Hour {
		t.Fatalf("unexpected RefreshTTL: %v", cfg.JWT.RefreshTTL)
	}
	if cfg.JWT.RefreshSessionTTL != 12*time.Hour {
		t.Fatalf("unexpected RefreshSessionTTL: %v", cfg.JWT.RefreshSessionTTL)
	}
}

func setMinimalEnv(t *testing.T) {
	t.Helper()
	t.Setenv("JWT_SECRET", "secret")
	t.Setenv("DATABASE_URL", "postgres://u:p@h/paca")
	t.Setenv("REDIS_URL", "redis://localhost:6379/0")
	t.Setenv("ADMIN_USERNAME", "admin")
	t.Setenv("ADMIN_PASSWORD", "password")
	t.Setenv("STORAGE_ACCESS_KEY_ID", "access-key")
	t.Setenv("STORAGE_SECRET_ACCESS_KEY", "secret-key")
}

// DB_APP_ROLE (ADR-036 T2, SPA-9343): off when unset, a plain role name when
// set, and a startup error — not a silent fallback to the owner — otherwise.
func TestLoad_DBAppRole(t *testing.T) {
	setMinimalEnv(t)
	t.Setenv("DB_APP_ROLE", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Database.AppRole != "" {
		t.Fatalf("expected no app role, got %q", cfg.Database.AppRole)
	}

	t.Setenv("DB_APP_ROLE", " paca_app ")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Database.AppRole != "paca_app" {
		t.Fatalf("expected paca_app, got %q", cfg.Database.AppRole)
	}

	for _, bad := range []string{"Paca", "1paca", "paca app", `paca"`, "paca;drop", strings.Repeat("a", 64)} {
		t.Setenv("DB_APP_ROLE", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DB_APP_ROLE") {
			t.Fatalf("%q: expected a DB_APP_ROLE error, got %v", bad, err)
		}
	}
}

func TestLoad_MissingRequired(t *testing.T) {
	t.Setenv("JWT_SECRET", "")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("REDIS_URL", "")
	t.Setenv("ADMIN_USERNAME", "")
	t.Setenv("ADMIN_PASSWORD", "")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for missing required vars")
	}
	msg := err.Error()
	for _, key := range []string{"JWT_SECRET", "DATABASE_URL", "REDIS_URL", "ADMIN_USERNAME", "ADMIN_PASSWORD"} {
		if !strings.Contains(msg, key) {
			t.Fatalf("expected error to contain %s, got %q", key, msg)
		}
	}
}

func TestLoad_InvalidBoolOrDuration(t *testing.T) {
	t.Setenv("JWT_SECRET", "secret")
	t.Setenv("DATABASE_URL", "postgres://test")
	t.Setenv("REDIS_URL", "redis://localhost:6379/0")
	t.Setenv("ADMIN_USERNAME", "admin")
	t.Setenv("ADMIN_PASSWORD", "password")

	t.Setenv("COOKIE_SECURE", "definitely-not-bool")
	if _, err := Load(); err == nil {
		t.Fatal("expected bool parse error")
	}

	t.Setenv("COOKIE_SECURE", "false")
	t.Setenv("JWT_ACCESS_TTL", "invalid")
	if _, err := Load(); err == nil {
		t.Fatal("expected duration parse error")
	}
}

func TestLoad_PluginLimits_Defaults(t *testing.T) {
	setLoadDefaults(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Plugins.Limits.MaxCallDuration != 5*time.Second {
		t.Fatalf("expected default MaxCallDuration 5s, got %v", cfg.Plugins.Limits.MaxCallDuration)
	}
	if cfg.Plugins.Limits.MaxMemoryPages != 1024 {
		t.Fatalf("expected default MaxMemoryPages 1024, got %d", cfg.Plugins.Limits.MaxMemoryPages)
	}
	if cfg.Plugins.Limits.MaxRequestBodyBytes != 10*1024*1024 {
		t.Fatalf("expected default MaxRequestBodyBytes 10MiB, got %d", cfg.Plugins.Limits.MaxRequestBodyBytes)
	}
}

func TestLoad_PluginLimits_Custom(t *testing.T) {
	setLoadDefaults(t)
	t.Setenv("PLUGINS_MAX_CALL_DURATION", "30s")
	t.Setenv("PLUGINS_MAX_MEMORY_PAGES", "2048")
	t.Setenv("PLUGINS_MAX_REQUEST_BODY_BYTES", "1048576")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Plugins.Limits.MaxCallDuration != 30*time.Second {
		t.Fatalf("expected MaxCallDuration 30s, got %v", cfg.Plugins.Limits.MaxCallDuration)
	}
	if cfg.Plugins.Limits.MaxMemoryPages != 2048 {
		t.Fatalf("expected MaxMemoryPages 2048, got %d", cfg.Plugins.Limits.MaxMemoryPages)
	}
	if cfg.Plugins.Limits.MaxRequestBodyBytes != 1048576 {
		t.Fatalf("expected MaxRequestBodyBytes 1048576, got %d", cfg.Plugins.Limits.MaxRequestBodyBytes)
	}
}

func TestLoad_PluginLimits_InvalidValues(t *testing.T) {
	setLoadDefaults(t)
	t.Setenv("PLUGINS_MAX_CALL_DURATION", "not-a-duration")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid PLUGINS_MAX_CALL_DURATION")
	}

	setLoadDefaults(t)
	t.Setenv("PLUGINS_MAX_MEMORY_PAGES", "not-a-uint")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid PLUGINS_MAX_MEMORY_PAGES")
	}

	setLoadDefaults(t)
	t.Setenv("PLUGINS_MAX_REQUEST_BODY_BYTES", "not-an-int")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid PLUGINS_MAX_REQUEST_BODY_BYTES")
	}
}

func TestLoad_AdminUsernameTooShort(t *testing.T) {
	setLoadDefaults(t)
	t.Setenv("ADMIN_USERNAME", "ab")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for short admin username")
	}
	if !strings.Contains(err.Error(), "ADMIN_USERNAME") || !strings.Contains(err.Error(), "3") {
		t.Fatalf("expected ADMIN_USERNAME length error, got %q", err.Error())
	}
}

// SPA-19262: only a deployment without the Vortex sign-in needs the password.
func TestLoad_AdminPasswordIsOptionalWithVortex(t *testing.T) {
	setLoadDefaults(t)
	t.Setenv("ADMIN_PASSWORD", "")
	t.Setenv("OIDC_TENANT", "galaxy")
	t.Setenv("GALAXY_INTERNAL_SERVICE_SECRET", "s")
	t.Setenv("GALAXY_TRUSTED_ISSUER", "https://portal.example.test")
	t.Setenv("GALAXY_BEARER_AUDIENCE", "https://portal.example.test/mcp")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ADMIN_PASSWORD") {
		t.Fatalf("with platform tokens only: %v", err)
	}
	t.Setenv("OIDC_ISSUER", "https://portal.example.test")
	t.Setenv("OIDC_CLIENT_ID", "paca")
	t.Setenv("OIDC_CLIENT_SECRET", "s")
	t.Setenv("OIDC_REDIRECT_URL", "https://paca.example.test/callback")
	if _, err := Load(); err != nil {
		t.Fatalf("with the Vortex sign-in: %v", err)
	}
}

func TestLoad_AdminPasswordTooShort(t *testing.T) {
	setLoadDefaults(t)
	t.Setenv("ADMIN_PASSWORD", "short")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for short admin password")
	}
	if !strings.Contains(err.Error(), "ADMIN_PASSWORD") || !strings.Contains(err.Error(), "8") {
		t.Fatalf("expected ADMIN_PASSWORD length error, got %q", err.Error())
	}
}

// setLoadDefaults is a helper that seeds the minimum valid env vars so that
// individual driver tests only need to set the vars they are exercising.
func setLoadDefaults(t *testing.T) {
	t.Helper()
	t.Setenv("ENV", "test")
	t.Setenv("PORT", "8080")
	t.Setenv("COOKIE_SECURE", "false")
	t.Setenv("JWT_SECRET", "secret")
	t.Setenv("JWT_ACCESS_TTL", "15m")
	t.Setenv("JWT_REFRESH_TTL", "168h")
	t.Setenv("JWT_REFRESH_SESSION_TTL", "24h")
	t.Setenv("DATABASE_URL", "postgres://test")
	t.Setenv("REDIS_URL", "redis://localhost:6379/0")
	t.Setenv("ADMIN_USERNAME", "admin")
	t.Setenv("ADMIN_PASSWORD", "password")
	t.Setenv("STORAGE_ACCESS_KEY_ID", "access-key")
	t.Setenv("STORAGE_SECRET_ACCESS_KEY", "secret-key")
}

func TestPortalOrigin(t *testing.T) {
	cases := []struct {
		name     string
		dockSrc  string
		explicit string
		want     string
	}{
		{
			name:    "derives from absolute dock src",
			dockSrc: "https://ai.spaxeai.com/dock.js",
			want:    "https://ai.spaxeai.com",
		},
		{
			name:     "explicit override wins even with a dock src set",
			dockSrc:  "https://ai.spaxeai.com/dock.js",
			explicit: "https://ai.example-tenant.com",
			want:     "https://ai.example-tenant.com",
		},
		{
			name:     "explicit override strips a trailing slash",
			explicit: "https://ai.example-tenant.com/",
			want:     "https://ai.example-tenant.com",
		},
		{
			name: "relative dock src names no estate",
			// A same-origin bridge path carries no scheme/host to derive from.
			// No fallback to any estate: bootstrap logs the gap instead.
			dockSrc: "/dock.js",
			want:    "",
		},
		{
			name: "empty everything names no estate",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := portalOrigin(tc.dockSrc, tc.explicit); got != tc.want {
				t.Fatalf("portalOrigin(%q, %q) = %q, want %q", tc.dockSrc, tc.explicit, got, tc.want)
			}
		})
	}
}

func setMinimalLoadEnv(t *testing.T) {
	t.Helper()
	t.Setenv("JWT_SECRET", "secret")
	t.Setenv("DATABASE_URL", "postgres://test")
	t.Setenv("REDIS_URL", "redis://localhost:6379/0")
	t.Setenv("ADMIN_USERNAME", "admin")
	t.Setenv("ADMIN_PASSWORD", "password")
	t.Setenv("STORAGE_ACCESS_KEY_ID", "access-key")
	t.Setenv("STORAGE_SECRET_ACCESS_KEY", "secret-key")
}

// SPA-6550: delegated-bearer JIT is on by default for the MCP gateway only,
// and follows the deployment's OIDC_AUTO_CREATE_USERS policy.
func TestLoad_BearerJITDefaultsAndPolicyCoupling(t *testing.T) {
	setMinimalLoadEnv(t)
	t.Setenv("GALAXY_BEARER_AUTO_CREATE_USERS", "")
	t.Setenv("GALAXY_BEARER_JIT_DELEGATORS", "")
	t.Setenv("OIDC_AUTO_CREATE_USERS", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.Security.GalaxyBearerAutoCreateUsers {
		t.Fatal("bearer JIT must default on")
	}
	if got := cfg.Security.GalaxyBearerJITDelegators; len(got) != 1 || got[0] != "galaxy-gateway" {
		t.Fatalf("default delegators = %v, want [galaxy-gateway]", got)
	}

	t.Setenv("OIDC_AUTO_CREATE_USERS", "false")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Security.GalaxyBearerAutoCreateUsers {
		t.Fatal("OIDC_AUTO_CREATE_USERS=false must also turn bearer JIT off")
	}

	t.Setenv("OIDC_AUTO_CREATE_USERS", "true")
	t.Setenv("GALAXY_BEARER_AUTO_CREATE_USERS", "false")
	t.Setenv("GALAXY_BEARER_JIT_DELEGATORS", "galaxy-gateway, jarvis-service")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Security.GalaxyBearerAutoCreateUsers {
		t.Fatal("GALAXY_BEARER_AUTO_CREATE_USERS=false must turn bearer JIT off")
	}
	if got := cfg.Security.GalaxyBearerJITDelegators; len(got) != 2 || got[1] != "jarvis-service" {
		t.Fatalf("delegators = %v", got)
	}

	t.Setenv("GALAXY_BEARER_AUTO_CREATE_USERS", "maybe")
	if _, err := Load(); err == nil {
		t.Fatal("an unparsable GALAXY_BEARER_AUTO_CREATE_USERS must fail startup")
	}
}

// SPA-18972: who may install plugins follows where identity comes from, and the
// platform can set it either way.
func TestLoad_PluginManagement(t *testing.T) {
	oidc := map[string]string{
		"OIDC_ISSUER": "https://portal.example.test", "OIDC_CLIENT_ID": "paca", "OIDC_CLIENT_SECRET": "s",
		"OIDC_REDIRECT_URL": "https://paca.example.test/callback", "OIDC_TENANT": "galaxy",
		"GALAXY_INTERNAL_SERVICE_SECRET": "service-secret",
	}
	bearer := map[string]string{
		"GALAXY_TRUSTED_ISSUER": "https://portal.example.test", "GALAXY_BEARER_AUDIENCE": "aud", "OIDC_TENANT": "galaxy",
		"GALAXY_INTERNAL_SERVICE_SECRET": "service-secret",
	}
	for _, c := range []struct {
		name                  string
		env                   map[string]string
		set                   string
		managed, adminInstall bool
	}{
		{"standalone", nil, "", false, true},
		{"standalone, turned off", nil, "false", false, false},
		{"Vortex login", oidc, "", true, false},
		{"Vortex bearer", bearer, "", true, false},
		{"Vortex login, turned on", oidc, "true", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			setMinimalEnv(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			t.Setenv("PLUGINS_ADMIN_INSTALL", c.set)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Plugins.Managed != c.managed || cfg.Plugins.AdminInstall != c.adminInstall {
				t.Errorf("managed=%v adminInstall=%v, want %v %v",
					cfg.Plugins.Managed, cfg.Plugins.AdminInstall, c.managed, c.adminInstall)
			}
		})
	}
}

func TestLoad_PluginCatalogPin(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	for value, ok := range map[string]bool{"": true, sum: true, strings.ToUpper(sum): true, "abcd": false, "not-hex": false} {
		setMinimalEnv(t)
		t.Setenv("PLUGINS_MARKETPLACE_CATALOG_SHA256", value)
		cfg, err := Load()
		if (err == nil) != ok {
			t.Errorf("%q: err = %v, want ok = %v", value, err, ok)
		}
		if err == nil && cfg.Plugins.MarketplaceCatalogSHA256 != strings.ToLower(value) {
			t.Errorf("%q: pin = %q", value, cfg.Plugins.MarketplaceCatalogSHA256)
		}
	}
}

func TestLoad_PluginFilePins(t *testing.T) {
	a, b := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	for value, want := range map[string]map[string]string{
		"":                {},
		"com.paca.a=" + a: {"com.paca.a": a},
		" com.paca.a = " + strings.ToUpper(a) + ", com.paca.b=" + b + ",": {"com.paca.a": a, "com.paca.b": b},
		"com.paca.a":                           nil,
		"=" + a:                                nil,
		"com.paca.a=abcd":                      nil,
		"com.paca.a=" + a + ",com.paca.a=" + b: nil,
	} {
		setMinimalEnv(t)
		t.Setenv("PLUGINS_FILES_SHA256", value)
		cfg, err := Load()
		if (err == nil) != (want != nil) {
			t.Errorf("%q: err = %v", value, err)
		} else if err == nil && !maps.Equal(cfg.Plugins.FilesSHA256, want) {
			t.Errorf("%q: %v", value, cfg.Plugins.FilesSHA256)
		}
	}
}
