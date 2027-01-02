// Package config loads runtime configuration from environment variables and
// optional .env files.
package config

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Minimum lenths enforced across the entire stack — install.sh, the Go
// config loader, and the frontend auth-validation module all use these.
const (
	minUsernameLength = 3
	minPasswordLength = 8
)

// Load reads .env (if present) then environment variables and returns a
// validated Config.  Missing required keys cause a non-nil error that names
// every absent variable so operators see all gaps at once.
func Load() (*Config, error) {
	// .env is optional; ignore "file not found" error.
	_ = godotenv.Load()

	accessTTL, err := parseDuration(env("JWT_ACCESS_TTL", "15m"))
	if err != nil {
		return nil, fmt.Errorf("config: JWT_ACCESS_TTL: %w", err)
	}
	refreshTTL, err := parseDuration(env("JWT_REFRESH_TTL", "168h"))
	if err != nil {
		return nil, fmt.Errorf("config: JWT_REFRESH_TTL: %w", err)
	}
	refreshSessionTTL, err := parseDuration(env("JWT_REFRESH_SESSION_TTL", "24h"))
	if err != nil {
		return nil, fmt.Errorf("config: JWT_REFRESH_SESSION_TTL: %w", err)
	}
	sessionMaxTTL, err := parseDuration(env("JWT_SESSION_MAX_TTL", "720h"))
	if err != nil {
		return nil, fmt.Errorf("config: JWT_SESSION_MAX_TTL: %w", err)
	}
	if sessionMaxTTL <= 0 {
		return nil, fmt.Errorf("config: JWT_SESSION_MAX_TTL must be greater than zero")
	}

	cookieSecure, err := strconv.ParseBool(env("COOKIE_SECURE", "false"))
	if err != nil {
		return nil, fmt.Errorf("config: COOKIE_SECURE: %w", err)
	}

	// Collect all missing required keys before returning so the caller sees
	// every problem in a single error rather than one failure at a time.
	var errs []error

	secret, err := requireEnv("JWT_SECRET")
	if err != nil {
		errs = append(errs, err)
	}

	dsn, err := requireEnv("DATABASE_URL")
	if err != nil {
		errs = append(errs, err)
	}
	dbAppRole := strings.TrimSpace(env("DB_APP_ROLE", ""))
	if dbAppRole != "" && !validRoleName(dbAppRole) {
		errs = append(errs, fmt.Errorf("config: DB_APP_ROLE=%q is not a plain lower-case role name", dbAppRole))
	}

	redisURL, err := requireEnv("REDIS_URL")
	if err != nil {
		errs = append(errs, err)
	}

	cacheProjectTTL, err := parseDuration(env("CACHE_PROJECT_TTL", "5m"))
	if err != nil {
		return nil, fmt.Errorf("config: CACHE_PROJECT_TTL: %w", err)
	}
	cacheConfigTTL, err := parseDuration(env("CACHE_CONFIG_TTL", "10m"))
	if err != nil {
		return nil, fmt.Errorf("config: CACHE_CONFIG_TTL: %w", err)
	}
	cacheSprintTTL, err := parseDuration(env("CACHE_SPRINT_TTL", "2m"))
	if err != nil {
		return nil, fmt.Errorf("config: CACHE_SPRINT_TTL: %w", err)
	}

	marketplaceTimeout, err := parseDuration(env("PLUGINS_MARKETPLACE_TIMEOUT", "20s"))
	if err != nil {
		return nil, fmt.Errorf("config: PLUGINS_MARKETPLACE_TIMEOUT: %w", err)
	}

	// Defaults here must match pluginrt.DefaultResourceLimits().
	pluginMaxCallDuration, err := parseDuration(env("PLUGINS_MAX_CALL_DURATION", "5s"))
	if err != nil {
		return nil, fmt.Errorf("config: PLUGINS_MAX_CALL_DURATION: %w", err)
	}
	pluginMaxMemoryPages, err := parseUint32(env("PLUGINS_MAX_MEMORY_PAGES", "1024"))
	if err != nil {
		return nil, fmt.Errorf("config: PLUGINS_MAX_MEMORY_PAGES: %w", err)
	}
	pluginMaxRequestBodyBytes, err := parseInt64(env("PLUGINS_MAX_REQUEST_BODY_BYTES", "10485760"))
	if err != nil {
		return nil, fmt.Errorf("config: PLUGINS_MAX_REQUEST_BODY_BYTES: %w", err)
	}

	adminUser, err := requireEnv("ADMIN_USERNAME")
	if err != nil {
		errs = append(errs, err)
	} else if len(strings.TrimSpace(adminUser)) < minUsernameLength {
		errs = append(errs, fmt.Errorf(
			"config: ADMIN_USERNAME must be at least %d characters", minUsernameLength))
	}

	storageAccessKey, err := requireEnv("STORAGE_ACCESS_KEY_ID")
	if err != nil {
		errs = append(errs, err)
	}

	storageSecretKey, err := requireEnv("STORAGE_SECRET_ACCESS_KEY")
	if err != nil {
		errs = append(errs, err)
	}

	storageUseSSL, err := strconv.ParseBool(env("STORAGE_USE_SSL", "false"))
	if err != nil {
		return nil, fmt.Errorf("config: STORAGE_USE_SSL: %w", err)
	}

	oidcAutoCreate, err := strconv.ParseBool(env("OIDC_AUTO_CREATE_USERS", "true"))
	if err != nil {
		return nil, fmt.Errorf("config: OIDC_AUTO_CREATE_USERS: %w", err)
	}

	bearerAutoCreate, err := strconv.ParseBool(env("GALAXY_BEARER_AUTO_CREATE_USERS", "true"))
	if err != nil {
		return nil, fmt.Errorf("config: GALAXY_BEARER_AUTO_CREATE_USERS: %w", err)
	}

	// OIDC SSO (ADR-038) is optional and off unless OIDC_ISSUER is set, but a
	// half-configured issuer would only surface as a broken login redirect at
	// runtime — surface the gaps at startup instead.
	oidcIssuer := strings.TrimRight(env("OIDC_ISSUER", ""), "/")
	oidcRedirectURL := env("OIDC_REDIRECT_URL", "")
	publicURL := env("PUBLIC_URL", "")
	oidcTenant := strings.ToLower(strings.TrimSpace(env("OIDC_TENANT", "")))
	if oidcIssuer != "" {
		if oidcTenant == "" {
			errs = append(errs, fmt.Errorf("config: OIDC_TENANT must be set when OIDC_ISSUER is set (ADR-058: the deployment names the one tenant it serves)"))
		}
		if oidcRedirectURL == "" && publicURL != "" {
			oidcRedirectURL = strings.TrimRight(publicURL, "/") + "/api/v1/auth/oidc/callback"
		}
		if os.Getenv("OIDC_CLIENT_ID") == "" {
			errs = append(errs, fmt.Errorf("config: OIDC_CLIENT_ID must be set when OIDC_ISSUER is set"))
		}
		if os.Getenv("OIDC_CLIENT_SECRET") == "" {
			errs = append(errs, fmt.Errorf("config: OIDC_CLIENT_SECRET must be set when OIDC_ISSUER is set"))
		}
		if oidcRedirectURL == "" {
			errs = append(errs, fmt.Errorf("config: OIDC_REDIRECT_URL (or PUBLIC_URL) must be set when OIDC_ISSUER is set"))
		}
	}

	// Trusted-issuer bearer auth never runs without an audience (PACA-2): a
	// token identity minted for another resource must not open Paca.
	trustedIssuer := strings.TrimRight(env("GALAXY_TRUSTED_ISSUER", ""), "/")
	portal := portalOrigin(env("GALAXY_DOCK_SRC", ""), env("GALAXY_PORTAL_ORIGIN", ""))
	audience := bearerAudience(env("GALAXY_BEARER_AUDIENCE", ""), portal)
	if trustedIssuer != "" && audience == "" {
		errs = append(errs, fmt.Errorf("config: GALAXY_BEARER_AUDIENCE must be set when GALAXY_TRUSTED_ISSUER is set (or set GALAXY_PORTAL_ORIGIN to an absolute http(s) URL to derive <origin>%s)", bearerAudiencePath))
	}

	adminPass := env("ADMIN_PASSWORD", "")
	if oidcIssuer == "" {
		// Without the Vortex sign-in this is the first way in (SPA-19262), also
		// where platform bearer tokens are accepted.
		if adminPass == "" {
			_, err := requireEnv("ADMIN_PASSWORD")
			errs = append(errs, err)
		} else if len(adminPass) < minPasswordLength {
			errs = append(errs, fmt.Errorf(
				"config: ADMIN_PASSWORD must be at least %d characters", minPasswordLength))
		}
	}

	// With Vortex identities, every session refresh and API key asks Identity
	// whether the person is still a member (SPA-18987). Without the secret
	// nobody can be asked, and everyone would get a 503 one call at a time.
	if (oidcIssuer != "" || trustedIssuer != "") &&
		env("GALAXY_INTERNAL_SERVICE_SECRET", env("INTERNAL_SERVICE_SECRET", "")) == "" {
		errs = append(errs, fmt.Errorf("config: GALAXY_INTERNAL_SERVICE_SECRET must be set when OIDC_ISSUER or GALAXY_TRUSTED_ISSUER is set"))
	}

	// ADR-058, mở rộng: MỘT tiến trình phục vụ NHIỀU tenant.
	//
	// PACA_TENANTS liệt kê các tenant, tenant đầu tiên là tenant CHÍNH và
	// mặc định là OIDC_TENANT. Tenant chính giữ nguyên xi ba giá trị mà bản
	// triển khai đang chạy — DATABASE_URL, REDIS_URL, STORAGE_BUCKET nguyên
	// văn — nên bật đa tenant KHÔNG dời dữ liệu của ai. Tenant thêm vào lấy
	// tên dẫn xuất từ chính ba giá trị ấy.
	//
	// Có thể ghi đè từng tenant khi tên dẫn xuất không hợp:
	//   PACA_TENANT_DSN_<CODE>     PACA_TENANT_REDIS_<CODE>
	//   PACA_TENANT_BUCKET_<CODE>
	tenants, tenantErrs := buildTenants(oidcTenant, dsn, redisURL, env("STORAGE_BUCKET", "paca"))
	errs = append(errs, tenantErrs...)
	// Nor without a tenant (SPA-18220): every platform token names the tenant
	// it acts in, and a nameless deployment has nothing to compare it with —
	// it would refuse them all, one 401 at a time.
	if trustedIssuer != "" && len(tenants) > 0 && tenants[0].Code == "" {
		errs = append(errs, fmt.Errorf("config: OIDC_TENANT (or PACA_TENANTS) must be set when GALAXY_TRUSTED_ISSUER is set"))
	}

	// ADR-058 D7: with SSO configured the password door is closed unless the
	// operator opens it explicitly; without SSO it is the only door.
	localLoginDefault := "true"
	if oidcIssuer != "" {
		localLoginDefault = "false"
	}
	localLogin, err := strconv.ParseBool(env("AUTH_LOCAL_LOGIN_ENABLED", localLoginDefault))
	if err != nil {
		return nil, fmt.Errorf("config: AUTH_LOCAL_LOGIN_ENABLED: %w", err)
	}

	// Plugins run code inside this process, so where Vortex is the source of
	// identity the platform decides what is installed, not a workspace admin.
	pluginsManaged := oidcIssuer != "" || trustedIssuer != ""
	pluginsAdminInstall, err := strconv.ParseBool(env("PLUGINS_ADMIN_INSTALL", strconv.FormatBool(!pluginsManaged)))
	if err != nil {
		return nil, fmt.Errorf("config: PLUGINS_ADMIN_INSTALL: %w", err)
	}
	catalogSHA256 := strings.ToLower(strings.TrimSpace(env("PLUGINS_MARKETPLACE_CATALOG_SHA256", "")))
	if sum, err := hex.DecodeString(catalogSHA256); err != nil || (len(sum) != 0 && len(sum) != sha256.Size) {
		errs = append(errs, fmt.Errorf("config: PLUGINS_MARKETPLACE_CATALOG_SHA256 is not a SHA-256 in hex"))
	}
	pluginFiles, err := parsePluginPins(env("PLUGINS_FILES_SHA256", ""))
	if err != nil {
		errs = append(errs, fmt.Errorf("config: PLUGINS_FILES_SHA256: %w", err))
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	return &Config{
		Env: env("ENV", "development"),
		Server: ServerConfig{
			Port:         env("PORT", "8080"),
			CookieSecure: cookieSecure,
			PublicURL:    publicURL,
		},
		Database: DatabaseConfig{
			DSN:     dsn,
			AppRole: dbAppRole,
		},
		Redis: RedisConfig{
			URL: redisURL,
		},
		Cache: CacheConfig{
			ProjectTTL: cacheProjectTTL,
			ConfigTTL:  cacheConfigTTL,
			SprintTTL:  cacheSprintTTL,
		},
		JWT: JWTConfig{
			Secret:            secret,
			AccessTTL:         accessTTL,
			RefreshTTL:        refreshTTL,
			RefreshSessionTTL: refreshSessionTTL,
			SessionMaxTTL:     sessionMaxTTL,
		},
		Admin: AdminConfig{
			Username:    adminUser,
			Password:    adminPass,
			NewPassword: rand.Text,
		},
		Storage: StorageConfig{
			Provider:        env("STORAGE_PROVIDER", "minio"),
			Endpoint:        env("STORAGE_ENDPOINT", "minio:9000"),
			PublicURL:       env("STORAGE_PUBLIC_URL", ""),
			Region:          env("STORAGE_REGION", "us-east-1"),
			Bucket:          env("STORAGE_BUCKET", "paca"),
			AccessKeyID:     storageAccessKey,
			SecretAccessKey: storageSecretKey,
			UseSSL:          storageUseSSL,
		},
		Security: SecurityConfig{
			// ENCRYPTION_KEY should be a 64-character lowercase hex string
			// representing 32 bytes (AES-256).
			// Backward compatibility: fall back to legacy GITHUB_ENCRYPTION_KEY.
			EncryptionKey: env("ENCRYPTION_KEY", env("GITHUB_ENCRYPTION_KEY", "")),
			// AGENT_API_KEY is optional; when set the API accepts it as a
			// static service key for the AI agent without a DB lookup.
			AgentAPIKey: env("AGENT_API_KEY", ""),
			// GALAXY_TRUSTED_ISSUER enables Vortex RS256 bearer auth (ADR-038).
			GalaxyTrustedIssuer: trustedIssuer,
			// Extra iss claim values accepted for tokens signed by the trusted
			// issuer's JWKS (identity's mint-service-token stamps
			// iss="galaxy-nexus", not the discovery URL).
			GalaxyTrustedIssuerClaims: splitCommaList(env("GALAXY_TRUSTED_ISSUER_CLAIMS", "")),
			// Header impersonation stays off unless explicitly "enabled"
			// (ADR-038 kill-switch; identity from signed tokens, not headers).
			AgentHeaderImpersonation: strings.EqualFold(env("AGENT_HEADER_IMPERSONATION", "disabled"), "enabled"),
			// Bearer-token audience/scope enforcement (PACA-C1). Audience is
			// mandatory with a trusted issuer (checked above); the
			// resource-scope prefix defaults to "mcp:paca:" so
			// foreign-resource tokens that carry scopes are rejected out of
			// the box (tokens without a scope claim are unaffected).
			GalaxyBearerAudience:      audience,
			GalaxyResourceScopePrefix: strings.TrimSpace(env("GALAXY_RESOURCE_SCOPE_PREFIX", "mcp:paca:")),
			GalaxyFleetScopePrefix:    strings.TrimSpace(env("GALAXY_FLEET_SCOPE_PREFIX", "mcp:galaxy:")),
			GalaxyLegacyScopePrefixes: splitCommaList(env("GALAXY_LEGACY_SCOPE_PREFIXES", "mcp:pm:")),
			// Delegated-bearer JIT (SPA-6550): on only when OIDC_AUTO_CREATE_USERS
			// is on too, and only for tokens presented by these delegators.
			GalaxyBearerAutoCreateUsers: bearerAutoCreate && oidcAutoCreate,
			GalaxyBearerJITDelegators:   splitCommaList(env("GALAXY_BEARER_JIT_DELEGATORS", "galaxy-gateway")),
			// Identity-sync webhook shared secret (ADR-040).  env() treats a
			// defined-but-empty variable as unset, mirroring the sender's
			// VORTEX_WEBHOOK_SECRET-or-NEXUS_WEBHOOK_SECRET fallback chain.
			VortexWebhookSecret: env("VORTEX_WEBHOOK_SECRET", env("NEXUS_WEBHOOK_SECRET", "")),
		},
		Plugins: PluginsConfig{
			// PLUGINS_STORE controls where WASM binaries are loaded from.
			// "local" reads from the local filesystem; "s3" reads from the
			// object-storage bucket configured via STORAGE_* variables.
			Store:                 env("PLUGINS_STORE", "local"),
			WASMDir:               env("PLUGINS_WASM_DIR", "./plugins/local/backend"),
			FrontendDir:           env("PLUGINS_FRONTEND_DIR", "./plugins/local/frontend"),
			MCPDir:                env("PLUGINS_MCP_DIR", "./plugins/local/mcp"),
			S3Prefix:              env("PLUGINS_S3_PREFIX", "plugins"),
			MarketplaceCatalogURL: env("PLUGINS_MARKETPLACE_CATALOG_URL", "https://raw.githubusercontent.com/Paca-AI/paca-plugins/master/catalog/plugins.json"),
			MarketplaceTimeout:    marketplaceTimeout,

			MarketplaceCatalogSHA256: catalogSHA256,
			FilesSHA256:              pluginFiles,
			AdminInstall:             pluginsAdminInstall,
			Managed:                  pluginsManaged,
			Limits: PluginLimitsConfig{
				MaxCallDuration:     pluginMaxCallDuration,
				MaxMemoryPages:      pluginMaxMemoryPages,
				MaxRequestBodyBytes: pluginMaxRequestBodyBytes,
			},
		},
		OIDC: OIDCConfig{
			Issuer:          oidcIssuer,
			ClientID:        env("OIDC_CLIENT_ID", ""),
			ClientSecret:    env("OIDC_CLIENT_SECRET", ""),
			RedirectURL:     oidcRedirectURL,
			Scopes:          env("OIDC_SCOPES", "openid profile email"),
			AutoCreateUsers: oidcAutoCreate,
			DefaultRole:     env("OIDC_DEFAULT_ROLE", "USER"),
			ButtonLabel:     env("OIDC_BUTTON_LABEL", "Sign in with Vortex"),
			Tenant:          oidcTenant,
		},
		LocalLoginEnabled: localLogin,
		AIAgentURL:        env("AI_AGENT_URL", "http://ai-agent:8080"),
		// Galaxy chat dock (ADR-038 P3.2) — empty keeps the dock disabled.
		GalaxyDockSrc: env("GALAXY_DOCK_SRC", ""),
		PortalOrigin:  portal,
		// Galaxy platform AI for one-shot write-with-ai (ADR-038). Empty
		// IdentityURL/ServiceSecret disables the feature (returns 503).
		GalaxyAI: func() GalaxyAIConfig {
			idURL := env("GALAXY_IDENTITY_URL", "")
			proxy := env("GALAXY_AI_PROXY_URL", "")
			if proxy == "" && idURL != "" {
				proxy = strings.TrimRight(idURL, "/") + "/ai/v1"
			}
			return GalaxyAIConfig{
				IdentityURL:   idURL,
				ServiceSecret: env("GALAXY_INTERNAL_SERVICE_SECRET", ""),
				ProxyURL:      proxy,
				Role:          env("GALAXY_AI_ROLE", "paca-ai"),
			}
		}(),
		// Wiki-backed Documentation (ADR-042). Empty APIURL/APIToken
		// disables the surface (routes stay unregistered).
		Wiki: WikiConfig{
			APIURL:    env("WIKI_API_URL", ""),
			APIToken:  env("WIKI_API_TOKEN", ""),
			PublicURL: env("WIKI_PUBLIC_URL", ""),
		},
		Tenants: tenants,
	}, nil
}

// buildTenants turns PACA_TENANTS into one TenantConfig per tenant.
//
// The primary tenant is the list's first entry and keeps baseDSN, baseRedis
// and baseBucket verbatim. Every other tenant gets a derived name — database
// `<base>_<code>`, Valkey logical database index N, bucket `<base>-<code>` —
// unless an explicit override says otherwise.
//
// Deliberately strict: an unparseable DSN or a tenant list longer than the
// Valkey index space is a startup error, not a warning. A tenant silently
// sharing another tenant's database is the one failure this whole design
// exists to prevent, so it must not be reachable by misconfiguration.
func buildTenants(primary, baseDSN, baseRedis, baseBucket string) ([]TenantConfig, []error) {
	var errs []error

	codes := splitList(env("PACA_TENANTS", primary))
	if len(codes) == 0 {
		// No OIDC and no tenant list: one NAMELESS tenant holding the bare
		// values. Deliberately not an error — the rest of the code then has
		// exactly one shape to reason about, never "zero or more".
		codes = []string{""}
	}
	if primary != "" {
		// The OIDC tenant is the primary whatever order the list is written
		// in — it is the one holding the data that already exists.
		codes = moveToFront(codes, primary)
		if !containsStr(codes, primary) {
			codes = append([]string{primary}, codes...)
		}
	}

	seen := map[string]bool{}
	out := make([]TenantConfig, 0, len(codes))
	for i, code := range codes {
		// An empty code is legitimate ONLY as the single nameless tenant of
		// a deployment with no SSO; anywhere else it is a stray comma.
		if seen[code] || (code == "" && i > 0) {
			continue
		}
		seen[code] = true
		t := TenantConfig{Code: code}
		up := strings.ToUpper(strings.ReplaceAll(code, "-", "_"))

		if v := env("PACA_TENANT_DSN_"+up, ""); v != "" {
			t.DSN = v
		} else if i == 0 {
			t.DSN = baseDSN
		} else {
			d, err := deriveDSN(baseDSN, code)
			if err != nil {
				errs = append(errs, fmt.Errorf("config: tenant %q: %w", code, err))
				continue
			}
			t.DSN = d
		}

		if v := env("PACA_TENANT_REDIS_"+up, ""); v != "" {
			t.RedisURL = v
		} else if i == 0 {
			t.RedisURL = baseRedis
		} else {
			rd, err := deriveRedisDB(baseRedis, i)
			if err != nil {
				errs = append(errs, fmt.Errorf("config: tenant %q: %w", code, err))
				continue
			}
			t.RedisURL = rd
		}

		if v := env("PACA_TENANT_BUCKET_"+up, ""); v != "" {
			t.Bucket = v
		} else if i == 0 {
			t.Bucket = baseBucket
		} else {
			t.Bucket = baseBucket + "-" + code
		}

		out = append(out, t)
	}
	if len(out) == 0 {
		errs = append(errs, fmt.Errorf("config: PACA_TENANTS resolved to no tenant at all"))
	}
	return out, errs
}

// deriveDSN returns baseDSN pointing at the database `<name>_<code>`.
func deriveDSN(baseDSN, code string) (string, error) {
	u, err := url.Parse(baseDSN)
	if err != nil {
		return "", fmt.Errorf("DATABASE_URL is not a URL: %w", err)
	}
	name := strings.TrimPrefix(u.Path, "/")
	if name == "" {
		return "", fmt.Errorf("DATABASE_URL names no database")
	}
	u.Path = "/" + name + "_" + strings.ReplaceAll(code, "-", "_")
	return u.String(), nil
}

// deriveRedisDB returns baseRedis pointing at logical database `index`.
// Valkey ships 16 by default; asking for more is refused here rather than
// discovered as a runtime SELECT error under load.
func deriveRedisDB(baseRedis string, index int) (string, error) {
	if index > 15 {
		return "", fmt.Errorf("more tenants than Valkey logical databases (index %d > 15); give this tenant an explicit PACA_TENANT_REDIS_<CODE>", index)
	}
	u, err := url.Parse(baseRedis)
	if err != nil {
		return "", fmt.Errorf("REDIS_URL is not a URL: %w", err)
	}
	u.Path = "/" + strconv.Itoa(index)
	return u.String(), nil
}

func splitList(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func containsStr(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func moveToFront(list []string, want string) []string {
	out := make([]string, 0, len(list))
	for _, v := range list {
		if v == want {
			out = append([]string{v}, out...)
			continue
		}
		out = append(out, v)
	}
	return out
}

// portalOrigin returns the platform portal's origin (scheme://host[:port]).
//
// An explicit GALAXY_PORTAL_ORIGIN always wins. Otherwise it is derived from
// dockSrc's own origin — the dock bundle and the portal are the same
// platform, so a working dock URL already proves the right host. When BOTH
// are empty (or the dock URL is relative) it returns "" — there is no estate
// to name. It used to fall back to Galaxy's staging portal, which on every
// other estate sent people to somebody else's building; now bootstrap logs
// the gap loudly and the SPA hides the portal links instead (T7).
func portalOrigin(dockSrc, explicit string) string {
	if explicit != "" {
		return strings.TrimRight(explicit, "/")
	}
	if u, err := url.Parse(dockSrc); err == nil && u.Scheme != "" && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return ""
}

// bearerAudiencePath is Paca's resource path in the Vortex gateway registry.
// The MCP gateway and AgentOps both mint tokens for <portal origin> + this.
const bearerAudiencePath = "/paca-mcp"

// bearerAudience returns the aud value enforced on trusted-issuer bearers: the
// explicit one, else the estate's own Paca resource derived from its portal
// origin. It returns "" when neither names an audience.
func bearerAudience(explicit, portal string) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	u, err := url.Parse(portal)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	return portal + bearerAudiencePath
}

// env returns the environment variable value or a fallback default.
func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// requireEnv returns the value of the named environment variable, or an error
// if the variable is unset or empty.
func requireEnv(key string) (string, error) {
	if v := os.Getenv(key); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("config: %s must be set", key)
}

func parseDuration(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", s, err)
	}
	return d, nil
}

func parseUint32(s string) (uint32, error) {
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid uint32 %q: %w", s, err)
	}
	return uint32(v), nil
}

func parseInt64(s string) (int64, error) {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid int64 %q: %w", s, err)
	}
	return v, nil
}

// validRoleName reports whether s is a plain lower-case PostgreSQL role name
// ([a-z_][a-z0-9_]{0,62}) — the only shape DB_APP_ROLE accepts.
func validRoleName(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for i, c := range s {
		switch {
		case c == '_', c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// splitCommaList parses a comma-separated env value into trimmed, non-empty
// entries.  An empty or all-whitespace value yields nil.
func splitCommaList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// parsePluginPins reads "name=sha256,name=sha256".
func parsePluginPins(value string) (map[string]string, error) {
	pins := map[string]string{}
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		name, sum, _ := strings.Cut(item, "=")
		name, sum = strings.TrimSpace(name), strings.ToLower(strings.TrimSpace(sum))
		if raw, err := hex.DecodeString(sum); name == "" || err != nil || len(raw) != sha256.Size {
			return nil, fmt.Errorf("%q is not <plugin name>=<SHA-256 in hex>", item)
		}
		if _, twice := pins[name]; twice {
			return nil, fmt.Errorf("%q is listed twice", name)
		}
		pins[name] = sum
	}
	return pins, nil
}
