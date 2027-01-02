// Package bootstrap wires up all application dependencies and exposes a
// runnable *App.
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"database/sql"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"golang.org/x/crypto/bcrypt"

	"github.com/Paca-AI/api/internal/config"
	globalroledom "github.com/Paca-AI/api/internal/domain/globalrole"
	plugindom "github.com/Paca-AI/api/internal/domain/plugin"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/authz"
	"github.com/Paca-AI/api/internal/platform/cache"
	"github.com/Paca-AI/api/internal/platform/database"
	"github.com/Paca-AI/api/internal/platform/galaxyai"
	"github.com/Paca-AI/api/internal/platform/logger"
	"github.com/Paca-AI/api/internal/platform/messaging"
	oidcplatform "github.com/Paca-AI/api/internal/platform/oidc"
	pluginrt "github.com/Paca-AI/api/internal/platform/plugin"
	"github.com/Paca-AI/api/internal/platform/secret"
	"github.com/Paca-AI/api/internal/platform/storage"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
	"github.com/Paca-AI/api/internal/platform/wiki"
	pgRepo "github.com/Paca-AI/api/internal/repository/postgres"
	redisRepo "github.com/Paca-AI/api/internal/repository/redis"
	agentsvc "github.com/Paca-AI/api/internal/service/agent"
	apikeysvc "github.com/Paca-AI/api/internal/service/apikey"
	attachmentsvc "github.com/Paca-AI/api/internal/service/attachment"
	authsvc "github.com/Paca-AI/api/internal/service/auth"
	componentsvc "github.com/Paca-AI/api/internal/service/component"
	galaxyauthsvc "github.com/Paca-AI/api/internal/service/galaxyauth"
	globalrolesvc "github.com/Paca-AI/api/internal/service/globalrole"
	membershipsvc "github.com/Paca-AI/api/internal/service/membership"
	nexussyncsvc "github.com/Paca-AI/api/internal/service/nexussync"
	notificationsvc "github.com/Paca-AI/api/internal/service/notification"
	pluginsvc "github.com/Paca-AI/api/internal/service/plugin"
	projectsvc "github.com/Paca-AI/api/internal/service/project"
	sprintsvc "github.com/Paca-AI/api/internal/service/sprint"
	tasksvc "github.com/Paca-AI/api/internal/service/task"
	usersvc "github.com/Paca-AI/api/internal/service/user"
	versionsvc "github.com/Paca-AI/api/internal/service/version"
	wikispacesvc "github.com/Paca-AI/api/internal/service/wikispace"
	workflowsvc "github.com/Paca-AI/api/internal/service/workflow"
	worklogsvc "github.com/Paca-AI/api/internal/service/worklog"
	"github.com/Paca-AI/api/internal/transport/http/handler"
	httpmw "github.com/Paca-AI/api/internal/transport/http/middleware"
	"github.com/Paca-AI/api/internal/transport/http/router"
	"github.com/Paca-AI/api/internal/worker"
	"github.com/Paca-AI/api/migrations"
)

// agentBotUserID is the fixed UUID of the built-in agent bot user seeded on
// startup.  The AI agent service authenticates as this user when it presents
// the AGENT_API_KEY configured in the SecurityConfig. It is also reused as
// the generic "system actor" for automated changes with no human actor (see
// userdom.SystemActorUserID).
var agentBotUserID = userdom.SystemActorUserID

// App holds the HTTP server and any resources that need graceful shutdown.
type App struct {
	server  *http.Server
	tenants []*tenantApp
	mux     *tenantMux
	log     *slog.Logger
}

// tenantApp is one tenant's entire dependency graph: its own database, its
// own Valkey logical database, its own bucket, its own repositories,
// services, router and background consumers.
//
// Nothing is shared between two tenantApps except the HTTP listener and the
// JWT signing secret. That is the whole isolation story, and it is worth
// stating plainly: two tenants cannot see each other's rows because they are
// not talking to the same database, not because a WHERE clause remembered to
// filter. A forgotten filter is a leak; a different connection cannot leak.
type tenantApp struct {
	code    string
	handler http.Handler
	// users / globalRoles are this tenant's OWN repositories, exposed only so
	// the platform bootstrap route (tenant_admin.go) can appoint a tenant's
	// first admin without opening a second connection to its database, and so
	// the identity webhook can close a person's account in every tenant
	// (nexussync.EveryTenant). Nothing else may reach across tenants through
	// them.
	users       *pgRepo.UserRepository
	globalRoles *pgRepo.GlobalRoleRepository
	// userService is the SAME use-case the admin API uses, borrowed by the
	// platform user plane (tenant_users.go) so both go through one set of
	// invariants rather than two that can drift.
	userService userdom.Service
	// membership asks Identity about this tenant's people; nil without Vortex.
	membership           memberGate
	oidc                 *handler.OIDCHandler
	nexusWebhook         *handler.NexusWebhookHandler // nil when no webhook secret is set
	publisher            *messaging.Publisher
	activityConsumer     *worker.ActivityConsumer
	notificationConsumer *worker.NotificationConsumer
	pluginEventConsumer  *worker.PluginEventConsumer
	workflowConsumer     *worker.WorkflowConsumer
}

// New builds one dependency graph per configured tenant and puts a single
// HTTP server in front of them.
func New(cfg *config.Config) (*App, error) {
	log := logger.New(cfg.Env)

	// One verifier for trusted-issuer tokens, shared by the multiplexer (which
	// tenant is this?) and every tenant's own authentication (is it mine?), so
	// both judge a token by the same keys. nil when no issuer is trusted.
	var trustedIssuer *oidcplatform.Provider
	if cfg.Security.GalaxyTrustedIssuer != "" {
		trustedIssuer = oidcplatform.NewProviderWithIssuerClaims(
			cfg.Security.GalaxyTrustedIssuer, cfg.Security.GalaxyTrustedIssuerClaims)
	}

	apps := make([]*tenantApp, 0, len(cfg.Tenants))
	byCode := make(map[string]*tenantApp, len(cfg.Tenants))
	for _, tc := range cfg.Tenants {
		tlog := log
		if tc.Code != "" {
			tlog = log.With("tenant", tc.Code)
		}
		app, err := newTenant(cfg, tc, trustedIssuer, tlog)
		if err != nil {
			return nil, fmt.Errorf("bootstrap: tenant %q: %w", tc.Code, err)
		}
		apps = append(apps, app)
		byCode[tc.Code] = app
	}
	if len(apps) == 0 {
		return nil, fmt.Errorf("bootstrap: no tenant configured")
	}

	// The OIDC callback arrives before anyone knows which tenant it belongs
	// to — the answer is inside the id_token, which only the exchange can
	// read. So every tenant's OIDC handler can hand a finished login to any
	// other tenant's, and the primary's is the one the router reaches.
	peers := make(map[string]*handler.OIDCHandler, len(apps))
	for _, a := range apps {
		if a.oidc != nil {
			peers[a.code] = a.oidc
		}
	}
	for _, a := range apps {
		if a.oidc != nil {
			a.oidc.WithPeers(peers)
		}
	}

	// An identity event reaches the primary's webhook and is about a person, who
	// may have an account in any tenant (SPA-18298).
	if webhook := apps[0].nexusWebhook; webhook != nil {
		mirrors := make([]nexussyncsvc.TenantMirror, 0, len(apps))
		for _, a := range apps {
			mirrors = append(mirrors, nexussyncsvc.TenantMirror{Tenant: a.code, Users: a.users})
		}
		webhook.WithApplier(nexussyncsvc.NewEveryTenant(mirrors[0], mirrors[1:], log))
	}

	resolver := tenantResolver{
		session: jwttoken.New(cfg.JWT.Secret, cfg.JWT.AccessTTL, cfg.JWT.RefreshTTL),
	}
	if trustedIssuer != nil {
		resolver.platform = trustedIssuer
		resolver.audience = cfg.Security.GalaxyBearerAudience
	}
	mux := newTenantMux(apps[0], byCode, resolver, log)
	// ADR-038 T7: the one route that may act on a tenant it was not routed to.
	// Off unless the platform secret is configured — see tenant_admin.go.
	mux.internal = newTenantAdminHandler(byCode, cfg.GalaxyAI.ServiceSecret, log)
	mux.internalUsers = &tenantUsersHandler{h: mux.internal}
	srv := &http.Server{
		Addr:         ":" + cfg.Server.Port,
		Handler:      mux,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	codes := make([]string, 0, len(apps))
	for _, a := range apps {
		codes = append(codes, a.code)
	}
	log.Info("tenants ready", "tenants", codes, "primary", apps[0].code)

	return &App{server: srv, tenants: apps, mux: mux, log: log}, nil
}

// poolBudget divides the API's share of Postgres connections among the
// tenants. The total is deliberately well under a default max_connections of
// 100: the bridges, the backup job and psql itself all need to get in, and a
// server that refuses the backup because the API took every slot has traded a
// small problem for a large one.
//
// The floor matters more than the ceiling. Below about four connections a
// pool serialises requests, so past sixteen tenants this is no longer the
// right shape and the answer is a bigger max_connections or a pooler, not a
// thinner slice.
func poolBudget(tenants int) (open, idle int) {
	const budget = 60
	if tenants < 1 {
		tenants = 1
	}
	open = budget / tenants
	if open < 4 {
		open = 4
	}
	if open > 25 {
		open = 25
	}
	idle = open / 2
	if idle < 2 {
		idle = 2
	}
	return open, idle
}

// newTenant builds the whole dependency graph for exactly one tenant.
func newTenant(cfg *config.Config, tc config.TenantConfig, trustedIssuer *oidcplatform.Provider, log *slog.Logger) (*tenantApp, error) {
	// --- Platform -----------------------------------------------------------
	// Split ONE connection budget across the tenants rather than giving each
	// the single-pool default: N pools of 25 against a server that allows 100
	// is an outage waiting for the day someone adds the fifth tenant, and it
	// would arrive as "too many connections" under load — never in a test,
	// because a test never runs seven pools at once.
	open, idle := poolBudget(len(cfg.Tenants))
	// SPA-14150 (ADR-051): both pools bind app.tenant_id before every
	// statement — to the tenant the request's credential names (tenant_mux),
	// else to this tenant's own key. Every table is under FORCE RLS keyed on
	// it, so a request of another tenant that reaches this database reads and
	// writes nothing here.
	tenantKey := database.TenantKey(tc.Code)
	ownerDB, err := database.Open(database.Config{
		DSN:          tc.DSN,
		MaxOpenConns: open,
		MaxIdleConns: idle,
		Tenant:       tenantKey,
	}, log)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}

	// --- Schema migration ---------------------------------------------------
	// All statements use CREATE TABLE IF NOT EXISTS / INSERT … ON CONFLICT so
	// they are idempotent and safe to re-run on every startup. Always as the
	// OWNER: the app role below cannot run DDL. Migration 000034 stamps an
	// unmarked database with this tenant and REFUSES one marked for another
	// (ADR-051 D2), so a DSN pointing at the wrong tenant stops the boot here.
	if err := database.RunMigrationsFSForTenant(ownerDB.DB, migrations.FS, tc.Code); err != nil {
		return nil, fmt.Errorf("bootstrap: auto-migrate: %w", err)
	}
	log.Info("schema migrations applied")

	// --- Request-path connection (ADR-036 T2, SPA-9343) ---------------------
	// With DB_APP_ROLE set, everything below — repositories, workers, the
	// host's own reads for plugins — uses a pool on that non-superuser,
	// DML-only role. The owner pool shrinks to what setting up a plugin's own
	// role and schema needs.
	db := ownerDB
	if role := cfg.Database.AppRole; role != "" {
		if err := database.ProvisionAppRole(context.Background(), ownerDB.DB, tc.DSN, role); err != nil {
			return nil, fmt.Errorf("bootstrap: tenant %q: %w", tc.Code, err)
		}
		appDSN, err := database.AppRoleDSN(tc.DSN, role)
		if err != nil {
			return nil, fmt.Errorf("bootstrap: tenant %q: app role dsn: %w", tc.Code, err)
		}
		db, err = database.Open(database.Config{
			DSN:          appDSN,
			MaxOpenConns: open,
			MaxIdleConns: idle,
			Tenant:       tenantKey,
		}, log)
		if err != nil {
			return nil, fmt.Errorf("bootstrap: tenant %q: open as %s: %w", tc.Code, role, err)
		}
		var who string
		if err := db.QueryRowContext(context.Background(), `SELECT current_user`).Scan(&who); err != nil || who != role {
			return nil, fmt.Errorf("bootstrap: tenant %q: request pool is %q, want %q (%v)", tc.Code, who, role, err)
		}
		ownerDB.SetMaxOpenConns(2)
		ownerDB.SetMaxIdleConns(0)
		log.Info("request path runs on the app role", "tenant", tc.Code, "role", role)
	}

	redisClient, err := cache.NewClient(tc.RedisURL, log)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}

	cacheStore := cache.NewStore(redisClient, "paca:")

	publisher := messaging.NewPublisher(redisClient, log)

	// Every tenant in the process signs with the SAME secret, so a valid
	// signature proves only "we minted this", never "this workspace minted
	// this". Binding the manager to a tenant is what closes the gap: it
	// stamps the claim on the way out and refuses a foreign or missing one on
	// the way in.
	tokenManager := jwttoken.New(cfg.JWT.Secret, cfg.JWT.AccessTTL, cfg.JWT.RefreshTTL).
		ForTenant(tc.Code).
		WithSessionEndings(redisRepo.NewSessionEndings(redisClient))
	permissionStore := pgRepo.NewAuthzPermissionStore(db)
	authorizer := authz.NewAuthorizer(permissionStore)

	// --- Repositories -------------------------------------------------------
	userRepo := pgRepo.NewUserRepository(db)
	globalRoleRepo := pgRepo.NewGlobalRoleRepository(db)
	projectRepo := pgRepo.NewProjectRepository(db)
	taskRepo := pgRepo.NewTaskRepository(db)
	versionRepo := pgRepo.NewVersionRepository(db)
	componentRepo := pgRepo.NewComponentRepository(db)
	worklogRepo := pgRepo.NewWorklogRepository(db)
	wikiRepo := pgRepo.NewWikiRepository(db)
	activityRepo := pgRepo.NewTaskActivityRepository(db)
	notificationRepo := pgRepo.NewNotificationRepository(db)
	sprintRepo := pgRepo.NewSprintRepository(db)
	viewRepo := pgRepo.NewViewRepository(db)
	attachmentRepo := pgRepo.NewAttachmentRepository(db)
	refreshStore := redisRepo.NewRefreshTokenStore(redisClient)
	pluginRepo := pgRepo.NewPluginRepository(db)
	rawWorkflowRepo := pgRepo.NewWorkflowRepository(db)
	// Wraps rawWorkflowRepo with a cache for status-rule reads, invalidated
	// on writes — shared between workflowService and workflowConsumer below
	// so a rule edited via the API is visible to the very next automation
	// event. rawWorkflowRepo itself is kept around only for
	// StatusUsedByWorkflow, a Postgres-specific check outside the
	// workflowdom.Repository interface this decorator implements.
	workflowRepo := workflowsvc.NewCachedRepository(rawWorkflowRepo, cacheStore, cfg.Cache.ConfigTTL, log)

	// --- Admin seeding -------------------------------------------------------
	// seedDefaultRoles must run first so the ADMIN global role exists before
	// seedAdmin tries to reference it by FK.
	if err := seedDefaultRoles(context.Background(), db, userRepo, globalRoleRepo, cfg.Admin.Username, log); err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	// Only a deployment that names no tenant gets the password its operator
	// configured: one workspace, where that password is the way in.
	firstPassword := cfg.Admin.NewPassword
	if tc.Code == "" {
		firstPassword = func() string { return cfg.Admin.Password }
	}
	if err := seedAdmin(context.Background(), userRepo, globalRoleRepo, cfg.Admin.Username, firstPassword, log); err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	if err := seedAgentBotUser(context.Background(), userRepo, globalRoleRepo, log); err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}

	// --- Services -----------------------------------------------------------
	authService := authsvc.New(userRepo, tokenManager, refreshStore, cfg.JWT.RefreshTTL, cfg.JWT.RefreshSessionTTL).
		WithSessionMaxTTL(cfg.JWT.SessionMaxTTL)
	// SPA-18987: where Vortex owns the identities, every way in asks it whether
	// the person is a member of this tenant. nil without Vortex.
	var membershipGate *membershipsvc.Gate
	if cfg.DirectoryOwnsIdentity() {
		membershipGate = membershipsvc.NewGate(tc.Code, vortexidentity.FromEnv(), userRepo)
		authService.WithMembership(membershipGate)
	}
	userService := usersvc.New(userRepo, permissionStore, globalRoleRepo,
		usersvc.DirectoryOwnsIdentity(cfg.DirectoryOwnsIdentity()))
	globalRoleService := globalrolesvc.NewCachedService(globalrolesvc.New(globalRoleRepo), cacheStore, cfg.Cache.ConfigTTL, log)
	projectService := projectsvc.NewCachedService(projectsvc.New(projectRepo, taskRepo).WithPluginPermissions(pluginRepo), cacheStore, cfg.Cache.ProjectTTL, cfg.Cache.ConfigTTL, log)
	taskService := tasksvc.NewCachedService(tasksvc.New(taskRepo).WithWorkflowStatusChecker(rawWorkflowRepo), cacheStore, cfg.Cache.ConfigTTL, log)
	versionService := versionsvc.New(versionRepo)
	componentService := componentsvc.New(componentRepo)
	worklogService := worklogsvc.New(worklogRepo, worklogsvc.NewTaskOwnerChecker(taskRepo))
	// Wiki-backed Documentation (ADR-042). A disabled client (missing
	// WIKI_API_URL/WIKI_API_TOKEN) leaves the routes unregistered.
	// WIKI_PUBLIC_URL has no estate default; without it browser links fall
	// back to the internal API URL, which no browser can open — say so.
	if cfg.Wiki.APIURL != "" && cfg.Wiki.APIToken != "" && cfg.Wiki.PublicURL == "" {
		log.Error("config: WIKI_PUBLIC_URL is not set — wiki links will use the internal WIKI_API_URL; set it to this estate's wiki.<domain>")
	}
	wikiSpaceService := wikispacesvc.New(wikiRepo,
		wiki.New(cfg.Wiki.APIURL, cfg.Wiki.APIToken, cfg.Wiki.PublicURL),
		projectRepo, projectRepo, userRepo, log)
	sprintService := sprintsvc.NewCachedSprintService(sprintsvc.New(sprintRepo, taskRepo), cacheStore, cfg.Cache.SprintTTL, log)
	viewService := sprintsvc.NewCachedViewService(sprintsvc.NewViewService(viewRepo), cacheStore, cfg.Cache.SprintTTL, log)
	notificationService := notificationsvc.New(notificationRepo, projectRepo, publisher)
	agentRepo := pgRepo.NewAgentRepository(db)
	agentService := agentsvc.New(agentRepo, projectService, publisher, pluginRepo)
	if cfg.Security.EncryptionKey != "" {
		keyBytes, hexErr := secret.DecodeHexKey(cfg.Security.EncryptionKey)
		if hexErr != nil {
			log.Warn("agent LLM key encryption disabled: invalid ENCRYPTION_KEY", "error", hexErr)
		} else if enc, encErr := secret.NewEncryptor(keyBytes); encErr != nil {
			log.Warn("agent LLM key encryption disabled: encryptor init failed", "error", encErr)
		} else {
			agentService = agentService.WithEncryptor(enc)
			log.Info("agent LLM API key at-rest encryption enabled")
		}
	}
	activityService := tasksvc.NewActivityService(activityRepo, projectRepo, publisher).
		WithNotificationService(notificationService).
		WithAgentTrigger(agentService)
	notificationConsumer := worker.NewNotificationConsumer(redisClient, notificationService, log, projectRepo, agentService).
		WithActivityRecorder(activityService)
	activityConsumer := worker.NewActivityConsumer(redisClient, activityRepo, projectRepo, log)
	workflowService := workflowsvc.New(workflowRepo, taskRepo, projectRepo, publisher)
	workflowConsumer := worker.NewWorkflowConsumer(redisClient, workflowRepo, taskRepo, taskService, activityService, publisher, log)

	// Object storage — defaults to MinIO; switches to AWS S3 when STORAGE_PROVIDER=s3.
	storageClient, err := storage.NewS3Client(context.Background(), storage.S3Config{
		Endpoint:        cfg.Storage.Endpoint,
		PublicURL:       cfg.Storage.PublicURL,
		Region:          cfg.Storage.Region,
		Bucket:          tc.Bucket,
		AccessKeyID:     cfg.Storage.AccessKeyID,
		SecretAccessKey: cfg.Storage.SecretAccessKey,
		UseSSL:          cfg.Storage.UseSSL,
		ForcePathStyle:  cfg.Storage.Provider != "s3", // MinIO requires path-style
	})
	if err != nil {
		return nil, fmt.Errorf("bootstrap: storage client: %w", err)
	}
	if cfg.Storage.Provider != "s3" {
		if err := storageClient.EnsureBucket(context.Background(), tc.Bucket); err != nil {
			return nil, fmt.Errorf("bootstrap: ensure storage bucket: %w", err)
		}
	}

	attachmentService := attachmentsvc.New(attachmentRepo, attachmentsvc.NewTaskOwnerChecker(taskRepo), storageClient, tc.Bucket)

	// --- API Key management -------------------------------------------------
	apiKeyRepo := pgRepo.NewAPIKeyRepository(db)
	apiKeyService := apikeysvc.New(apiKeyRepo).WithTenant(tc.Code).WithOwners(userRepo, nil)
	if membershipGate != nil {
		apiKeyService.WithOwners(userRepo, membershipGate)
	}
	// Configure the static agent API key so the AI agent service can
	// authenticate without a database-stored key entry.
	if cfg.Security.AgentAPIKey != "" {
		apiKeyService.WithAgentKey(cfg.Security.AgentAPIKey, agentBotUserID)
	}
	// Legacy AGENT_API_KEY + X-Agent-ID header impersonation is disabled by
	// default (ADR-038); requests presenting the header are rejected with 401
	// unless AGENT_HEADER_IMPERSONATION=enabled.
	apiKeyService.WithAgentHeaderImpersonation(cfg.Security.AgentHeaderImpersonation)
	if cfg.Security.AgentHeaderImpersonation {
		log.Warn("legacy X-Agent-ID header impersonation is ENABLED — ADR-038 recommends the Vortex bearer act_as contract instead")
	}

	// --- Plugin infrastructure ----------------------------------------------
	// sqlx.DB embeds *sql.DB; plugin infrastructure uses the raw driver interface.
	sqlDB := db.DB

	pluginStore, err := newPluginStore(cfg, tc)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: plugin store: %w", err)
	}

	// SQL that comes with a plugin, migrations included, runs on a database role
	// that owns that plugin's schema and nothing else (SPA-18972). Where Vortex
	// is the source of identity and the request path still runs as the owner,
	// there is no such connection and no plugin is loaded.
	var pluginDB pluginrt.ScopedDatabase
	if cfg.Plugins.Managed && cfg.Database.AppRole == "" {
		log.Error("plugins are off: DB_APP_ROLE must be set where people sign in with Vortex", "tenant", tc.Code)
	} else {
		databases := database.NewPluginDatabases(ownerDB.DB, tc.DSN, tenantKey, log)
		if err := databases.ClosePublic(context.Background()); err != nil {
			log.Error("plugins are off: the database could not be closed to them", "tenant", tc.Code, "error", err)
		} else {
			pluginDB = databases
		}
	}
	pluginMigrationRunner := pluginrt.NewMigrationRunner(pluginDB, pluginStore, log)

	pluginRuntime := pluginrt.NewRuntime(pluginStore, pluginrt.HostServices{
		DB:         sqlDB,
		PluginDB:   pluginDB,
		Log:        log,
		Publisher:  publisher,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
		Authorizer: authorizer,
		Config: map[string]string{
			plugindom.ConfigPublicURL: cfg.Server.PublicURL,
		},
		ConfigSecretsSet: map[string]bool{
			plugindom.ConfigEncryptionKey: cfg.Security.EncryptionKey != "",
		},
	}, pluginrt.ResourceLimits{
		MaxCallDuration:     cfg.Plugins.Limits.MaxCallDuration,
		MaxMemoryPages:      cfg.Plugins.Limits.MaxMemoryPages,
		MaxRequestBodyBytes: cfg.Plugins.Limits.MaxRequestBodyBytes,
	}, log)
	marketplaceClient := pluginrt.NewMarketplaceClient(cfg.Plugins.MarketplaceCatalogURL, cfg.Plugins.MarketplaceTimeout).
		WithPin(cfg.Plugins.MarketplaceCatalogSHA256, cfg.Plugins.Managed)
	installerHTTPClient := &http.Client{Timeout: cfg.Plugins.MarketplaceTimeout}
	pluginInstaller := pluginrt.NewInstaller(cfg.Plugins.WASMDir, cfg.Plugins.FrontendDir, cfg.Plugins.MCPDir, installerHTTPClient, log)

	pluginService := pluginsvc.New(pluginRepo)

	// Load all enabled plugins from the DB into the WASM runtime.
	installedPlugins, err := pluginService.ListPlugins(context.Background())
	if err != nil {
		return nil, fmt.Errorf("bootstrap: plugin: list: %w", err)
	}
	// Run per-plugin DB migrations before loading WASM modules. A plugin whose
	// migrations failed is not loaded: its code would meet a half-made schema.
	ready := installedPlugins[:0:0]
	for _, p := range installedPlugins {
		// Also for a plugin that is off, which may be turned on later: a schema
		// met at any other time than here is nobody's (ErrPluginSchemaTaken).
		if err := pluginMigrationRunner.Adopt(context.Background(), p.Name); err != nil {
			log.Error("plugin: could not take over its schema, not loading it", "name", p.Name, "error", err)
			continue
		}
		if !p.Enabled {
			continue
		}
		if err := pluginMigrationRunner.Run(context.Background(), *p); err != nil {
			log.Error("plugin: not loading it", "name", p.Name, "error", err)
			continue
		}
		ready = append(ready, p)
	}
	if err := pluginRuntime.LoadAll(context.Background(), ready); err != nil {
		log.Error("plugin: some plugins failed to load", "error", err)
	}

	// Forward every recorded activity (task created/updated/deleted, comments,
	// links, etc.) to subscribed plugins. ActivitySvc appends to the
	// StreamPluginEvents Valkey stream; this consumer reads it back and
	// dispatches to the plugin runtime — the API never calls into the plugin
	// runtime directly when recording an activity.
	pluginEventConsumer := worker.NewPluginEventConsumer(redisClient, pluginRuntime, log)

	pluginHandler := handler.NewPluginHandler(pluginService, pluginRuntime, projectRepo).
		WithRouteAuth(tokenManager, apiKeyService, authorizer).
		WithMarketplace(marketplaceClient, pluginInstaller, pluginMigrationRunner).
		WithAdminInstall(cfg.Plugins.AdminInstall)

	agentHandler := handler.NewAgentHandler(agentService, cfg.AIAgentURL).
		WithActivityRecorder(activityService).
		WithMemberRepo(projectRepo).
		WithGalaxyAI(galaxyai.New(
			cfg.GalaxyAI.IdentityURL,
			cfg.GalaxyAI.ServiceSecret,
			cfg.GalaxyAI.ProxyURL,
			cfg.GalaxyAI.Role,
		))
	convHandler := handler.NewConversationHandler(agentService)
	workflowHandler := handler.NewWorkflowHandler(workflowService)

	// --- Handlers -----------------------------------------------------------
	cookieCfg := handler.CookieConfig{
		Secure:            cfg.Server.CookieSecure,
		AccessTTL:         cfg.JWT.AccessTTL,
		RefreshTTL:        cfg.JWT.RefreshTTL,
		RefreshSessionTTL: cfg.JWT.RefreshSessionTTL,
	}

	authHandler := handler.NewAuthHandler(authService, cookieCfg).
		WithIdentityManagedByDirectory(cfg.DirectoryOwnsIdentity())
	if cfg.LocalLoginEnabled {
		authHandler = authHandler.WithLocalLogin()
	}

	// Galaxy chat dock (ADR-038 P3.2): advertise the dock bundle URL on the
	// public /auth/config endpoint so the SPA mounts it after login.
	if cfg.GalaxyDockSrc != "" {
		authHandler = authHandler.WithGalaxyDock(cfg.GalaxyDockSrc)
	}
	// PortalOrigin is empty when neither GALAXY_PORTAL_ORIGIN nor an absolute
	// GALAXY_DOCK_SRC is set. There is no estate-neutral default to fall back
	// to, so say so loudly; the SPA hides its portal links on an empty value.
	if cfg.PortalOrigin == "" {
		log.Error("config: portal origin unknown — set GALAXY_PORTAL_ORIGIN (or an absolute GALAXY_DOCK_SRC) to this estate's Vortex portal")
	}
	authHandler = authHandler.WithPortalOrigin(cfg.PortalOrigin)

	// --- Galaxy identity (ADR-038) -------------------------------------------
	// OIDC SSO login against the Vortex identity provider. Off unless
	// OIDC_ISSUER is set; discovery/JWKS are fetched lazily on first login.
	var oidcHandler *handler.OIDCHandler
	if cfg.OIDC.Enabled() {
		authHandler = authHandler.WithOIDC(cfg.OIDC.ButtonLabel)
		oidcProvider := oidcplatform.NewProvider(cfg.OIDC.Issuer)
		galaxyAuthService := galaxyauthsvc.New(userRepo, globalRoleRepo, cfg.OIDC.AutoCreateUsers, cfg.OIDC.DefaultRole, log).
			WithMembership(membershipGate)
		oidcHandler = handler.NewOIDCHandler(
			oidcProvider,
			handler.OIDCOptions{
				ClientID:     cfg.OIDC.ClientID,
				Tenant:       tc.Code,
				ClientSecret: cfg.OIDC.ClientSecret,
				RedirectURL:  cfg.OIDC.RedirectURL,
				Scopes:       cfg.OIDC.Scopes,
				PortalOrigin: cfg.PortalOrigin,
			},
			galaxyAuthService,
			authService,
			authHandler,
			[]byte(cfg.JWT.Secret),
			log,
		)
		log.Info("OIDC SSO login enabled", "issuer", cfg.OIDC.Issuer, "auto_create_users", cfg.OIDC.AutoCreateUsers)
	}

	// Trusted-issuer RS256 bearer auth: platform tokens (with act_as) map to
	// local users via users.oidc_sub; unknown principals are rejected.
	var galaxyBearer httpmw.GalaxyBearerAuthenticator
	if trustedIssuer != nil {
		// Audience + scope enforcement (PACA-C1): the aud claim is checked
		// against the configured resource id, and scope-bearing tokens must
		// target Paca (foreign-resource tokens rejected; read-only tokens
		// denied writes).
		bearer := galaxyauthsvc.NewBearerAuthenticator(trustedIssuer, userRepo, log).
			WithTenant(tc.Code).
			WithResourceAudience(cfg.Security.GalaxyBearerAudience).
			WithResourceScopePrefix(cfg.Security.GalaxyResourceScopePrefix).
			WithFleetScopePrefix(cfg.Security.GalaxyFleetScopePrefix).
			WithLegacyScopePrefixes(cfg.Security.GalaxyLegacyScopePrefixes).
			WithMembership(membershipGate)
		// Delegated JIT (SPA-6550): a person reaching Paca through the MCP
		// gateway before ever opening the web app gets a USER account, once
		// identity confirms them active and a member of THIS tenant.
		if cfg.Security.GalaxyBearerAutoCreateUsers {
			directory := vortexidentity.FromEnv()
			if !directory.Configured() {
				log.Warn("bearer JIT: GALAXY_INTERNAL_SERVICE_SECRET not set — identity cannot be asked, so delegated callers without a Paca account stay rejected")
			}
			bearer.WithDelegatedJIT(galaxyauthsvc.DelegatedJIT{
				Tenant:      tc.Code,
				Delegators:  cfg.Security.GalaxyBearerJITDelegators,
				Directory:   directory,
				Provisioner: galaxyauthsvc.New(userRepo, globalRoleRepo, false, userdom.RoleUser, log),
				Deleted:     userRepo,
				Gate:        membershipGate,
			})
		}
		galaxyBearer = bearer
		log.Info("Galaxy trusted-issuer bearer auth enabled",
			"issuer", cfg.Security.GalaxyTrustedIssuer,
			"extra_issuer_claims", cfg.Security.GalaxyTrustedIssuerClaims,
			"audience", cfg.Security.GalaxyBearerAudience,
			"resource_scope_prefix", cfg.Security.GalaxyResourceScopePrefix,
			"fleet_scope_prefix", cfg.Security.GalaxyFleetScopePrefix,
			"legacy_scope_prefixes", cfg.Security.GalaxyLegacyScopePrefixes,
			"delegated_jit", bearer.DelegatedJITEnabled(),
			"jit_delegators", cfg.Security.GalaxyBearerJITDelegators)
	}

	// Vortex identity-sync webhook receiver (ADR-040): applies user.changed
	// deprovision/restore pushes from the identity service.  Off unless the
	// shared webhook secret is configured.
	var nexusWebhookHandler *handler.NexusWebhookHandler
	if cfg.Security.VortexWebhookSecret != "" {
		nexusSyncService := nexussyncsvc.New(userRepo, log)
		nexusWebhookHandler = handler.NewNexusWebhookHandler(
			[]byte(cfg.Security.VortexWebhookSecret), nexusSyncService, log)
		log.Info("Vortex identity-sync webhook enabled (ADR-040)")
	} else {
		log.Warn("VORTEX_WEBHOOK_SECRET not set — identity-sync webhook disabled; a user disabled in Vortex keeps local access until token expiry (ADR-040)")
	}

	deps := router.Deps{
		TokenManager:         tokenManager,
		APIKeyAuth:           apiKeyService,
		GalaxyBearer:         galaxyBearer,
		Authorizer:           authorizer,
		Health:               handler.NewHealthHandler(),
		Auth:                 authHandler,
		LocalLoginEnabled:    cfg.LocalLoginEnabled,
		OIDC:                 oidcHandler,
		NexusWebhook:         nexusWebhookHandler,
		User:                 handler.NewUserHandler(userService, authService),
		GlobalRole:           handler.NewGlobalRoleHandler(globalRoleService, authorizer),
		ProjectVisibilitySvc: projectService,
		ProjectObjects:       pgRepo.NewProjectObjectRepository(db),
		Project:              handler.NewProjectHandler(projectService, authorizer, handler.WithProjectDefaultViews(viewService, taskService)),
		Task: handler.NewTaskHandler(taskService, viewService, activityService,
			handler.WithTaskPublisher(publisher)),
		Version:   handler.NewVersionHandler(versionService),
		Component: handler.NewComponentHandler(componentService),
		Worklog:   handler.NewWorklogHandler(worklogService).WithMemberRepo(projectRepo),
		Sprint: handler.NewSprintHandler(sprintService, viewService,
			handler.WithSprintDefaultTaskTypes(taskService),
			handler.WithSprintDefaultTaskStatuses(taskService),
		),
		View:         handler.NewViewHandler(viewService),
		Attachment:   handler.NewAttachmentHandler(attachmentService),
		Notification: handler.NewNotificationHandler(notificationService),
		APIKey:       handler.NewAPIKeyHandler(apiKeyService),
		Plugin:       pluginHandler,
		Agent:        agentHandler,
		Conversation: convHandler,
		Workflow:     workflowHandler,
		Wiki:         handler.NewWikiHandler(wikiSpaceService),
		Log:          log,
	}

	engine := router.New(deps)

	app := &tenantApp{
		code:                 tc.Code,
		handler:              engine,
		users:                userRepo,
		globalRoles:          globalRoleRepo,
		userService:          userService,
		oidc:                 oidcHandler,
		nexusWebhook:         nexusWebhookHandler,
		publisher:            publisher,
		activityConsumer:     activityConsumer,
		notificationConsumer: notificationConsumer,
		pluginEventConsumer:  pluginEventConsumer,
		workflowConsumer:     workflowConsumer,
	}
	if membershipGate != nil {
		app.membership = membershipGate
	}
	return app, nil
}

// Run starts every tenant's consumers and then the one HTTP server.
// It returns when the server stops.
func (a *App) Run() error {
	a.log.Info("starting server", "addr", a.server.Addr, "tenants", len(a.tenants))
	for _, t := range a.tenants {
		t.activityConsumer.Start(context.Background())
		t.notificationConsumer.Start(context.Background())
		t.pluginEventConsumer.Start(context.Background())
		t.workflowConsumer.Start(context.Background())
	}
	return a.server.ListenAndServe()
}

// Shutdown gracefully stops the server with the given timeout.
func (a *App) Shutdown(ctx context.Context) error {
	a.log.Info("shutting down server")
	for _, t := range a.tenants {
		t.activityConsumer.Stop()
		t.notificationConsumer.Stop()
		t.pluginEventConsumer.Stop()
		t.workflowConsumer.Stop()
		if t.publisher != nil {
			t.publisher.Close()
		}
	}
	return a.server.Shutdown(ctx)
}

// seedAdmin ensures the default admin account exists in the database.
// It must be called after seedDefaultRoles so the ADMIN global role exists.
// If the account already exists it is left unchanged.
//
// Only the hash of the password is kept: nothing logs it or writes it down. An
// operator who needs a password they can use sets one with RotateAdminCommand.
func seedAdmin(ctx context.Context, repo userdom.Repository, globalRoleRepo *pgRepo.GlobalRoleRepository, username string, newPassword func() string, log *slog.Logger) error {
	_, err := repo.FindByUsernameIncludingDeleted(ctx, username)
	if err == nil {
		// Admin already exists — nothing to do.
		return nil
	}
	if !errors.Is(err, userdom.ErrNotFound) {
		return fmt.Errorf("seed admin: lookup: %w", err)
	}

	// Resolve the ADMIN global role FK.
	adminRole, err := globalRoleRepo.FindByName(ctx, "ADMIN")
	if err != nil {
		return fmt.Errorf("seed admin: find ADMIN role: %w", err)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword()), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("seed admin: hash password: %w", err)
	}

	now := time.Now()
	admin := &userdom.User{
		ID:           uuid.New(),
		Username:     username,
		PasswordHash: string(hash),
		FullName:     "Admin",
		RoleID:       adminRole.ID,
		Role:         adminRole.Name,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	if err := repo.Create(ctx, admin); err != nil {
		return fmt.Errorf("seed admin: create: %w", err)
	}

	// Immediately assign the SUPER_ADMIN global role via users.role_id so the
	// admin user has full permissions from the first request.
	superAdminRole, err := globalRoleRepo.FindByName(ctx, "SUPER_ADMIN")
	if err != nil {
		return fmt.Errorf("seed admin: find SUPER_ADMIN role: %w", err)
	}
	if err := globalRoleRepo.ReplaceUserRoles(ctx, admin.ID, []uuid.UUID{superAdminRole.ID}); err != nil {
		return fmt.Errorf("seed admin: assign SUPER_ADMIN: %w", err)
	}

	log.Info("admin account created", "username", username)
	return nil
}

// seedAgentBotUser ensures the built-in agent bot user exists in the database.
// This user has the SUPER_ADMIN global role and is used as the identity for
// requests authenticated via AGENT_API_KEY.  The bot can never log in with a
// password because its password_hash is set to an invalid value.
func seedAgentBotUser(ctx context.Context, repo userdom.Repository, globalRoleRepo *pgRepo.GlobalRoleRepository, log *slog.Logger) error {
	_, err := repo.FindByUsernameIncludingDeleted(ctx, "_paca_agent_bot")
	if err == nil {
		// Already exists — nothing to do.
		return nil
	}
	if !errors.Is(err, userdom.ErrNotFound) {
		return fmt.Errorf("seed agent bot: lookup: %w", err)
	}

	superAdminRole, err := globalRoleRepo.FindByName(ctx, "SUPER_ADMIN")
	if err != nil {
		return fmt.Errorf("seed agent bot: find SUPER_ADMIN role: %w", err)
	}

	now := time.Now()
	bot := &userdom.User{
		ID:           agentBotUserID,
		Username:     "_paca_agent_bot",
		PasswordHash: userdom.NoPassword, // the bot cannot log in with a password
		FullName:     "Paca Agent Bot",
		RoleID:       superAdminRole.ID,
		Role:         superAdminRole.Name,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := repo.Create(ctx, bot); err != nil {
		return fmt.Errorf("seed agent bot: create: %w", err)
	}
	if err := globalRoleRepo.ReplaceUserRoles(ctx, bot.ID, []uuid.UUID{superAdminRole.ID}); err != nil {
		return fmt.Errorf("seed agent bot: assign SUPER_ADMIN: %w", err)
	}

	log.Info("agent bot user created")
	return nil
}

// projectTaskLookup implements githubsvc.TaskLookup using the project and task
// repositories.  It is used by the GitHub service to resolve a task-ID-prefix
// pattern (e.g. "PROJ-42") found in a branch name to the corresponding task.
type projectTaskLookup struct {
	projectRepo *pgRepo.ProjectRepository
	taskRepo    *pgRepo.TaskRepository
}

func (l *projectTaskLookup) FindTaskByProjectPrefixAndNumber(ctx context.Context, prefix string, number int64) (uuid.UUID, uuid.UUID, error) {
	project, err := l.projectRepo.FindByTaskIDPrefix(ctx, prefix)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	task, err := l.taskRepo.FindTaskByNumber(ctx, project.ID, number)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	return task.ID, task.ProjectID, nil
}

func seedDefaultRoles(
	ctx context.Context,
	db *sqlx.DB,
	userRepo userdom.Repository,
	globalRoleRepo *pgRepo.GlobalRoleRepository,
	adminUsername string,
	log *slog.Logger,
) error {
	for _, def := range authz.DefaultGlobalRoles() {
		role, err := globalRoleRepo.FindByName(ctx, def.Name)
		if err != nil {
			if !errors.Is(err, globalroledom.ErrNotFound) {
				return fmt.Errorf("seed global roles: find %s: %w", def.Name, err)
			}
			now := time.Now()
			if err := globalRoleRepo.Create(ctx, &globalroledom.GlobalRole{
				ID:          uuid.New(),
				Name:        def.Name,
				Permissions: permissionMap(def.Permissions),
				CreatedAt:   now,
				UpdatedAt:   now,
			}); err != nil {
				return fmt.Errorf("seed global roles: create %s: %w", def.Name, err)
			}
			continue
		}

		role.Permissions = permissionMap(def.Permissions)
		role.UpdatedAt = time.Now()
		if err := globalRoleRepo.Update(ctx, role); err != nil {
			return fmt.Errorf("seed global roles: update %s: %w", def.Name, err)
		}
	}

	if err := seedDefaultProjectRoleTemplates(ctx, db); err != nil {
		return err
	}

	adminUser, err := userRepo.FindByUsername(ctx, adminUsername)
	if err != nil {
		if errors.Is(err, userdom.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("seed global roles: load admin user: %w", err)
	}

	superAdminRole, err := globalRoleRepo.FindByName(ctx, "SUPER_ADMIN")
	if err != nil {
		return fmt.Errorf("seed global roles: load SUPER_ADMIN role: %w", err)
	}

	// Under the single-role schema users.role_id holds exactly one role.
	// Check whether the admin already has SUPER_ADMIN; if not, assign it (replacing whatever role they have).
	existingRoles, err := globalRoleRepo.ListUserRoles(ctx, adminUser.ID)
	if err != nil {
		return fmt.Errorf("seed global roles: list admin user roles: %w", err)
	}
	hasSuperAdmin := false
	for _, role := range existingRoles {
		if role.ID == superAdminRole.ID {
			hasSuperAdmin = true
			break
		}
	}
	if !hasSuperAdmin {
		if err := globalRoleRepo.ReplaceUserRoles(ctx, adminUser.ID, []uuid.UUID{superAdminRole.ID}); err != nil {
			return fmt.Errorf("seed global roles: assign SUPER_ADMIN: %w", err)
		}
		log.Info("assigned SUPER_ADMIN role to admin user", "username", adminUsername)
	}

	return nil
}

func seedDefaultProjectRoleTemplates(ctx context.Context, db *sqlx.DB) error {
	for _, def := range authz.DefaultProjectRoles() {
		permissionsRaw, err := json.Marshal(permissionMap(def.Permissions))
		if err != nil {
			return fmt.Errorf("seed project roles: marshal %s permissions: %w", def.Name, err)
		}

		var existingID string
		err = db.QueryRowContext(ctx,
			`SELECT id FROM project_roles WHERE project_id IS NULL AND role_name = $1`,
			def.Name,
		).Scan(&existingID)

		if errors.Is(err, sql.ErrNoRows) {
			now := time.Now()
			_, err = db.ExecContext(ctx,
				`INSERT INTO project_roles (id, project_id, role_name, permissions, created_at, updated_at)
				 VALUES ($1, NULL, $2, $3, $4, $5)`,
				uuid.NewString(), def.Name, permissionsRaw, now, now,
			)
			if err != nil {
				return fmt.Errorf("seed project roles: create template %s: %w", def.Name, err)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("seed project roles: find template %s: %w", def.Name, err)
		}

		_, err = db.ExecContext(ctx,
			`UPDATE project_roles SET permissions = $1, updated_at = $2 WHERE id = $3`,
			permissionsRaw, time.Now(), existingID,
		)
		if err != nil {
			return fmt.Errorf("seed project roles: update template %s: %w", def.Name, err)
		}
	}

	return nil
}

func permissionMap(permissions []authz.Permission) map[string]any {
	out := make(map[string]any, len(permissions))
	for _, p := range permissions {
		out[string(p)] = true
	}
	return out
}
