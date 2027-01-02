// Package config defines the typed configuration model for the API service.
package config

import "time"

// Config holds all runtime configuration for the service.
type Config struct {
	Server   ServerConfig
	Database DatabaseConfig
	Redis    RedisConfig
	Cache    CacheConfig
	JWT      JWTConfig
	Admin    AdminConfig
	Storage  StorageConfig
	Security SecurityConfig
	Plugins  PluginsConfig
	OIDC     OIDCConfig
	// LocalLoginEnabled keeps POST /auth/login (username/password) registered
	// (AUTH_LOCAL_LOGIN_ENABLED). ADR-058 D7: once OIDC is configured it
	// defaults to false — break-glass lives in the environment, never on the
	// UI; without OIDC it stays on so a bare deployment can still sign in.
	LocalLoginEnabled bool
	AIAgentURL        string // base URL of the ai-agent service, e.g. http://ai-agent:8080
	// GalaxyDockSrc is the Galaxy chat dock bundle URL advertised to the SPA
	// on the public /auth/config endpoint (GALAXY_DOCK_SRC, ADR-038 P3.2),
	// e.g. https://ai.skyplatform.net/dock.js or /dock.js (same-origin via
	// the gateway bridge).  Empty disables the dock.
	GalaxyDockSrc string
	// PortalOrigin is the platform portal's origin (scheme://host[:port], no
	// path) — where the SPA sends the user after logout and where the Galaxy
	// dock's own localStorage session lives (galaxy-dock.tsx reads THIS
	// origin's storage for an existing platform session before falling back
	// to SSO). Derived from GalaxyDockSrc when unset, since both name the
	// same platform and a second knob is one more thing to forget setting
	// per estate — every tenant deploy before 22/09/2026 forgot it, and the
	// hardcoded "https://ai.skyplatform.net" fallback silently pointed every
	// new estate's logout link and dock session lookup at Galaxy's own.
	PortalOrigin string
	// GalaxyAI configures the one-shot "write task description with AI"
	// feature (ADR-038). Empty IdentityURL/ServiceSecret disables it.
	GalaxyAI GalaxyAIConfig
	// Wiki configures the Wiki-backed Documentation surface (ADR-042).
	// Empty APIURL/APIToken disables it (routes stay unregistered).
	Wiki WikiConfig
	// Tenants are the Vortex tenants this ONE process serves, in declaration
	// order; the first is the primary. Never empty — a deployment with no
	// OIDC still gets a single tenant so there is exactly one shape of the
	// code to reason about, not two.
	Tenants []TenantConfig
	Env     string // development | production
}

// TenantConfig names one tenant and the three connections that ARE its
// isolation: its database, its Valkey logical database, and its object
// storage bucket. Nothing else about a tenant is configurable, because
// nothing else about a tenant differs — same schema, same code, same
// migrations. Tenancy in Paca is a choice of connection, not a column.
//
// The PRIMARY tenant keeps the bare, unsuffixed values the deployment
// already runs on (DATABASE_URL, REDIS_URL, STORAGE_BUCKET verbatim), so
// turning multi-tenancy on moves nobody's data. Additional tenants get
// suffixed names derived from the same base.
type TenantConfig struct {
	// Code is the Vortex tenant code, lowercase, e.g. "galaxy".
	Code string
	// DSN is this tenant's Postgres database.
	DSN string
	// RedisURL is this tenant's Valkey URL, differing from the others only
	// in the logical database index. Separate indexes keep every stream and
	// channel constant in internal/events untouched: two tenants publishing
	// to "paca.task_activities" never see each other because they are not
	// talking to the same database.
	RedisURL string
	// Bucket is this tenant's object storage bucket.
	Bucket string
}

// Primary returns the tenant a request falls back to when it names none —
// health checks, the login redirect, static errors.
func (c *Config) Primary() TenantConfig {
	if len(c.Tenants) == 0 {
		return TenantConfig{}
	}
	return c.Tenants[0]
}

// Tenant returns the configuration for code, and whether this deployment
// serves it at all.
func (c *Config) Tenant(code string) (TenantConfig, bool) {
	for _, t := range c.Tenants {
		if t.Code == code {
			return t, true
		}
	}
	return TenantConfig{}, false
}

// WikiConfig configures the Galaxy AI Wiki integration (ADR-042): Paca
// provisions one Wiki Folder (space) per project and proxies tree/search,
// acting as the requesting user via the platform act-as pattern.
type WikiConfig struct {
	// APIURL is the server-to-server Wiki base URL (WIKI_API_URL),
	// e.g. http://docx:3000.
	APIURL string
	// APIToken is the Paca service account's Wiki API token (WIKI_API_TOKEN)
	// sent as the bearer; the end user is named via X-Galaxy-Act-As.
	APIToken string
	// PublicURL is the browser-facing Wiki base URL (WIKI_PUBLIC_URL),
	// e.g. https://wiki.skyplatform.net. Defaults to APIURL.
	PublicURL string
}

// Enabled reports whether the Wiki integration is configured.
func (c WikiConfig) Enabled() bool { return c.APIURL != "" && c.APIToken != "" }

// GalaxyAIConfig configures the one-shot "write task description with AI"
// feature (ADR-038): the API mints a short-lived, non-privileged act_as token
// at the Vortex identity service and calls its OpenAI-compatible /ai/v1 proxy
// on behalf of the requesting user. This replaces the retired in-app agent
// (OpenHands) runtime — the agent surface is the platform ChatDock now, and
// this is the single in-context AI touchpoint left in Paca. The feature is
// disabled (write-with-ai returns 503) unless IdentityURL + ServiceSecret set.
type GalaxyAIConfig struct {
	// IdentityURL is the base URL of the Vortex identity service used to mint
	// act_as tokens (GALAXY_IDENTITY_URL), e.g. http://vortex-identity:8086.
	IdentityURL string
	// ServiceSecret is the platform INTERNAL_SERVICE_SECRET
	// (GALAXY_INTERNAL_SERVICE_SECRET) presented as X-Service-Secret when
	// minting. A leaked value can only mint non-privileged act_as tokens.
	ServiceSecret string
	// ProxyURL is the OpenAI-compatible chat base (GALAXY_AI_PROXY_URL),
	// default {IdentityURL}/ai/v1. Completions POST to {ProxyURL}/chat/completions.
	ProxyURL string
	// Role is the model capability role sent as the `model` field
	// (GALAXY_AI_ROLE); identity resolves it via ai_role_assignments. Default paca-ai.
	Role string
}

// OIDCConfig holds settings for OIDC SSO login against the Vortex identity
// provider (ADR-038).  The feature is disabled unless Issuer is set.
type OIDCConfig struct {
	// Issuer is the OIDC issuer base URL (OIDC_ISSUER), e.g.
	// https://ai.skyplatform.net/api/identity.  Discovery metadata is read
	// from {Issuer}/.well-known/openid-configuration.
	Issuer string
	// ClientID / ClientSecret identify this API as an OAuth client
	// (OIDC_CLIENT_ID / OIDC_CLIENT_SECRET, client_secret_post).
	ClientID     string
	ClientSecret string
	// RedirectURL is the externally reachable callback URL
	// (OIDC_REDIRECT_URL).  Defaults to
	// {PUBLIC_URL}/api/v1/auth/oidc/callback when PUBLIC_URL is set.
	RedirectURL string
	// Scopes is the space-separated scope list (OIDC_SCOPES,
	// default "openid profile email").
	Scopes string
	// AutoCreateUsers enables JIT user provisioning on first SSO login
	// (OIDC_AUTO_CREATE_USERS, default true).
	AutoCreateUsers bool
	// DefaultRole is the global role name assigned to JIT-created users
	// (OIDC_DEFAULT_ROLE, default "USER"), resolved against global_roles.
	DefaultRole string
	// ButtonLabel is the label the SPA shows on the SSO button
	// (OIDC_BUTTON_LABEL, default "Sign in with Vortex").
	ButtonLabel string
	// Tenant is the Vortex tenant this Paca deployment serves (OIDC_TENANT).
	// ADR-058 Đợt 4: the id_token names the tenant the person CHOSE at the
	// portal (`act_as_tenant`, else `tenant`); a login naming another tenant —
	// or none — is refused instead of landing in this workspace.
	Tenant string
}

// Enabled reports whether OIDC SSO login is configured.
func (c OIDCConfig) Enabled() bool { return c.Issuer != "" }

// DirectoryOwnsIdentity reports whether account emails and Vortex ids come
// only from Identity (SPA-18928). True as soon as Vortex identities decide
// whose account a request uses: browser sign-in (OIDC_ISSUER) or platform
// bearer tokens (GALAXY_TRUSTED_ISSUER). Both look accounts up by the same
// column, so one switch covers both.
func (c *Config) DirectoryOwnsIdentity() bool {
	return c.OIDC.Enabled() || c.Security.GalaxyTrustedIssuer != ""
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Port         string
	CookieSecure bool   // set Secure flag on auth cookies; enable when behind an SSL-terminating proxy
	PublicURL    string // externally reachable base URL (for example, https://paca.example.com)
}

// AdminConfig holds the default administrator credentials seeded on first startup.
type AdminConfig struct {
	Username string
	// Password (ADMIN_PASSWORD) is for a deployment without the Vortex sign-in,
	// read when its one nameless tenant is created (SPA-19262). No named tenant
	// gets it, the primary included; the preview of RotateAdminCommand still
	// tells which accounts have it from before.
	Password string
	// NewPassword makes a fresh random password: one for every named tenant that
	// is created, and one each time an operator replaces a password.
	NewPassword func() string
}

// DatabaseConfig holds the primary database connection settings.
type DatabaseConfig struct {
	DSN string
	// AppRole (DB_APP_ROLE, ADR-036 T2 / SPA-9343) is the non-superuser,
	// DML-only role the request path, workers and plugin runtime connect as.
	// The DSNs stay the OWNER's and are used only to create databases and
	// run migrations. Empty = everything keeps connecting as the owner.
	AppRole string
}

// RedisConfig holds Redis connection settings.
type RedisConfig struct {
	URL string
}

// CacheConfig holds TTL settings for the different cache categories.
//
// Each TTL controls how long the corresponding data is served from Valkey/Redis
// before a fresh database read is made.  Set a TTL to zero to disable caching
// for that category entirely.
//
// Environment variables (loaded by config.Load):
//
//	CACHE_PROJECT_TTL  – project + member data          (default: 5m)
//	CACHE_CONFIG_TTL   – task types, statuses, custom
//	                     field definitions, and roles    (default: 10m)
//	CACHE_SPRINT_TTL   – sprints and views               (default: 2m)
type CacheConfig struct {
	// ProjectTTL is the cache duration for project detail and member list data.
	ProjectTTL time.Duration
	// ConfigTTL is the cache duration for infrequently-changing project
	// configuration: task types, task statuses, custom field definitions, and
	// project roles.  Global roles also use this TTL.
	ConfigTTL time.Duration
	// SprintTTL is the cache duration for sprint and view configuration data.
	SprintTTL time.Duration
}

// JWTConfig holds JWT signing and expiry settings.
type JWTConfig struct {
	Secret            string
	AccessTTL         time.Duration
	RefreshTTL        time.Duration // persistent session (remember me = true)
	RefreshSessionTTL time.Duration // ephemeral session (remember me = false)
	SessionMaxTTL     time.Duration // whole session, from sign-in, however often refreshed
}

// StorageConfig holds object-storage settings.
// When Provider is "s3" the service connects to AWS S3 using the Region field.
// When Provider is "minio" (default) it targets the Endpoint URL.
// The bucket is created automatically on startup if it does not exist.
type StorageConfig struct {
	Provider        string // "s3" | "minio"  (default: "minio")
	Endpoint        string // MinIO URL, e.g. "minio:9000"; ignored for AWS S3
	PublicURL       string // public-facing base URL for presigned URLs, e.g. "http://localhost/storage"
	Region          string // AWS region; used for S3; also supplied to MinIO (can be any value)
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	UseSSL          bool // set true when Endpoint is HTTPS
}

// PluginsConfig holds runtime settings for the plugin subsystem.
type PluginsConfig struct {
	// Store selects where WASM plugin binaries are loaded from.
	// Accepted values: "local" (default) or "s3".
	// When "local", WASMDir is the root directory on the local filesystem.
	// When "s3", the Storage bucket and prefix are reused (STORAGE_BUCKET /
	// PLUGINS_S3_PREFIX).
	Store string

	// WASMDir is the local filesystem directory that contains plugin WASM
	// binaries.  Each plugin is expected at {WASMDir}/{pluginName}/backend.wasm.
	// Only used when Store is "local".  Defaults to "./plugins/local/backend".
	WASMDir string

	// FrontendDir is the local filesystem directory that contains extracted
	// frontend assets for installed plugins.
	// Each plugin is expected at {FrontendDir}/{pluginName}/assets/remoteEntry.js.
	FrontendDir string

	// MCPDir is the local filesystem directory that contains extracted MCP
	// bundles for installed plugins.  Served at /plugins-mcp/<pluginName>/.
	// Each plugin is expected at {MCPDir}/{pluginName}/mcp.js.
	MCPDir string

	// S3Prefix is the S3 key prefix used when Store is "s3".
	// Plugin WASM binaries are fetched from {S3Prefix}/{pluginName}/backend.wasm.
	S3Prefix string

	// MarketplaceCatalogURL points to a public JSON catalog in a GitHub repository
	// (for example, the raw URL of paca-plugins/catalog/plugins.json).
	MarketplaceCatalogURL string

	// MarketplaceTimeout is the HTTP timeout used when fetching marketplace
	// metadata and artifacts.
	MarketplaceTimeout time.Duration

	// MarketplaceCatalogSHA256 (PLUGINS_MARKETPLACE_CATALOG_SHA256) pins the
	// one catalog document plugins may be installed from, and through the
	// hashes in it the version and files of each. Empty = not pinned.
	MarketplaceCatalogSHA256 string

	// FilesSHA256 (PLUGINS_FILES_SHA256, "name=sha256,…") is the platform's
	// word on the files of a plugin that was registered without their hashes.
	// Without either, such a plugin is not loaded.
	FilesSHA256 map[string]string

	// AdminInstall (PLUGINS_ADMIN_INSTALL) lets a workspace's own admins
	// install, upgrade, change, enable and delete plugins. Only whoever runs
	// the deployment can set it. Off by default where people sign in with
	// Vortex; on by default on a standalone installation.
	AdminInstall bool

	// Managed is true where Vortex is the source of identity (OIDC_ISSUER or
	// GALAXY_TRUSTED_ISSUER). There plugins run only with DB_APP_ROLE set,
	// and the catalog installs only when it is pinned (SPA-18972).
	Managed bool

	// Limits holds resource limits enforced on plugin WASM execution.
	Limits PluginLimitsConfig
}

// PluginLimitsConfig holds resource limits enforced on plugin WASM module
// execution. Mirrors platform/plugin.ResourceLimits; see that type's field
// docs for why each limit exists.
type PluginLimitsConfig struct {
	// MaxCallDuration is the maximum time allowed for a single plugin
	// function call.
	MaxCallDuration time.Duration
	// MaxMemoryPages is the maximum number of 64-KiB WASM linear-memory pages
	// a plugin module may allocate.
	MaxMemoryPages uint32
	// MaxRequestBodyBytes is the maximum size of an inbound HTTP request body
	// that may be proxied to a plugin route, and of an event payload
	// dispatched to a plugin. 0 means "no limit".
	MaxRequestBodyBytes int64
}

// SecurityConfig holds secrets used by first-party and plugin features.
type SecurityConfig struct {
	// EncryptionKey is a 32-byte AES-256 key (hex-encoded) used to encrypt
	// sensitive data at rest.
	EncryptionKey string

	// AgentAPIKey is a pre-shared secret that the AI agent service uses to
	// authenticate against the Paca API.  When set, the API accepts this key
	// via the X-API-Key header and authenticates the request as the built-in
	// agent bot user — no database lookup is required.
	// Configure via the AGENT_API_KEY environment variable.
	AgentAPIKey string

	// GalaxyTrustedIssuer enables RS256 bearer authentication against the
	// Vortex identity provider (ADR-038): tokens signed by this issuer are
	// accepted on Authorization: Bearer, with the effective principal taken
	// from the act_as claim (falling back to sub) and mapped to
	// users.oidc_sub.  Same value as OIDC_ISSUER but an independent switch.
	// Configure via the GALAXY_TRUSTED_ISSUER environment variable.
	GalaxyTrustedIssuer string

	// GalaxyTrustedIssuerClaims lists ADDITIONAL iss claim values accepted on
	// bearer tokens whose signature verifies against the trusted issuer's
	// JWKS.  Needed because the Vortex identity service stamps service/act_as
	// tokens (its /internal/mint-service-token endpoint) with the logical
	// issuer name "galaxy-nexus" while its OIDC discovery/JWKS live at
	// GALAXY_TRUSTED_ISSUER.  The signature check — the actual trust
	// boundary — is unaffected.  Empty = strict (iss must equal
	// GALAXY_TRUSTED_ISSUER exactly).
	// Configure via GALAXY_TRUSTED_ISSUER_CLAIMS (comma-separated).
	GalaxyTrustedIssuerClaims []string

	// AgentHeaderImpersonation re-enables the legacy AGENT_API_KEY +
	// X-Agent-ID header impersonation path.  Disabled by default per
	// ADR-038 (identity must come from signed tokens, never headers).
	// Configure via AGENT_HEADER_IMPERSONATION=enabled.
	AgentHeaderImpersonation bool

	// GalaxyBearerAudience is the resource/audience identifier Paca enforces on
	// trusted-issuer bearer tokens (PACA-C1): a bearer token whose aud claim
	// does not include this value is rejected. Configure via
	// GALAXY_BEARER_AUDIENCE; unset, it is derived as
	// <GALAXY_PORTAL_ORIGIN>/paca-mcp. Mandatory with GALAXY_TRUSTED_ISSUER:
	// when neither names an audience, Load fails (PACA-2).
	GalaxyBearerAudience string

	// VortexWebhookSecret authenticates identity-sync webhook deliveries
	// (ADR-040): POST /api/v1/nexus/webhook is registered only when this is
	// set, and every delivery must carry a valid HMAC-SHA256 signature
	// computed with this shared secret over "<ts>." + raw body
	// (X-Nexus-Signature + X-Nexus-Timestamp headers).  Configure via
	// VORTEX_WEBHOOK_SECRET, falling back to NEXUS_WEBHOOK_SECRET — the same
	// chain the identity-side sender uses; empty means unset.
	VortexWebhookSecret string

	// GalaxyResourceScopePrefix is Paca's own OAuth resource-scope prefix (e.g.
	// "mcp:paca:") used to enforce scope on trusted-issuer bearer tokens
	// (PACA-C1): a token that carries resource-family scopes but none for Paca
	// is rejected as a foreign-resource token, and a token whose Paca scopes are
	// read-only is denied write methods. Only applies to tokens that actually
	// carry a scope claim. Empty disables scope enforcement. Configure via
	// GALAXY_RESOURCE_SCOPE_PREFIX (default "mcp:paca:").
	GalaxyResourceScopePrefix string

	// GalaxyFleetScopePrefix is the scope prefix an AGGREGATING MCP gateway
	// carries to reach the whole fleet through one connector (Vortex ADR-043).
	// A token carrying it is not a foreign-resource token: it is the designed
	// path, and Paca is one of the servers aggregated. Read/write is still
	// enforced on it. Empty = fleet scopes are treated as foreign.
	// Configure via GALAXY_FLEET_SCOPE_PREFIX (default "mcp:galaxy:").
	GalaxyFleetScopePrefix string

	// GalaxyLegacyScopePrefixes lists scope prefixes this service answered to
	// under a FORMER NAME. Paca was `pm`: the rename reached every tool name a
	// client sees but never reached identity's scope catalogue, which still
	// issues `mcp:pm:*` and has no `mcp:paca:*` row. Two spellings, one thing.
	// Configure via GALAXY_LEGACY_SCOPE_PREFIXES (default "mcp:pm:").
	GalaxyLegacyScopePrefixes []string

	// GalaxyBearerAutoCreateUsers enables just-in-time account creation on the
	// trusted-issuer bearer path for DELEGATED tokens (SPA-6550): a person who
	// reaches Paca through the aggregating MCP gateway before ever opening the
	// web app gets an account with the lowest built-in role (USER), after
	// identity confirms — live — that they are active and a member of this
	// tenant. Also requires OIDC_AUTO_CREATE_USERS (the deployment's general
	// "people get accounts on first use" policy); either false keeps the
	// bearer path reject-only. Configure via GALAXY_BEARER_AUTO_CREATE_USERS
	// (default true).
	GalaxyBearerAutoCreateUsers bool

	// GalaxyBearerJITDelegators lists the token subjects / actors trusted to
	// present a delegated token whose principal may be JIT-created (the
	// outermost act.sub of an RFC 8693 token, or the sub of a flat act_as
	// token). Configure via GALAXY_BEARER_JIT_DELEGATORS (comma-separated,
	// default "galaxy-gateway").
	GalaxyBearerJITDelegators []string
}
