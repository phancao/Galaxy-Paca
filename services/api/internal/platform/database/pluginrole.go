package database

// A plugin reads and writes data in its own schema only, and PostgreSQL is what
// says so (SPA-18972).
//
// Each plugin gets, in each tenant's database, a login role of its own that
// owns the plugin's schema and holds no privilege on anything else: no table of
// public, no schema of another plugin. Everything a plugin brings as SQL —
// its statements, its key-value store, its migrations — runs on that role.
// Core data reaches a plugin only through the host's own read functions.
//
// It is a separate LOGIN, not SET ROLE on a shared connection: a session that
// was switched to a role can switch itself back. And what PostgreSQL gives
// every role by default is taken back (ClosePublic), because a plugin's role is
// one of them.
//
// The owner connection creates these roles; the app role gains nothing. Their
// passwords are derived like the app role's and stored nowhere but as the
// cluster's own verifier.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
)

const (
	pluginRolePrefix = "paca_plugin_"
	// maxIdentifier is the longest name PostgreSQL keeps whole.
	maxIdentifier = 63
	// A plugin serves one call at a time; the second connection is for a
	// migration or a reload that overlaps it.
	pluginPoolSize = 2
	// pluginRoleConnections caps all of a plugin's connections to a tenant's
	// database, over every replica and a rolling restart. PostgreSQL holds it.
	pluginRoleConnections = 8
)

// PluginRoleName returns the login role of plugin in database dbName. Roles
// belong to the whole cluster while each tenant has its own database, so both
// are part of the name.
func PluginRoleName(dbName, plugin string) string {
	sum := sha256.Sum256([]byte(dbName + "\x00" + plugin))
	return pluginRolePrefix + hex.EncodeToString(sum[:16])
}

// PluginDatabases opens connections that are confined to one plugin's schema.
type PluginDatabases struct {
	owner    *sql.DB
	ownerDSN string
	tenant   string
	log      *slog.Logger
}

// ErrPluginSchemaTaken means a schema of the plugin's name holds data that is not
// known to be this plugin's. Whoever runs the deployment decides what becomes of
// it; until then the plugin is not set up.
var ErrPluginSchemaTaken = errors.New("a database schema of this name already exists")

// provisionMode says what may happen to a schema that is already there.
type provisionMode int

const (
	openOwn   provisionMode = iota // it must be the plugin's role's
	createNew                      // there must be none
	adoptOld                       // the owner's is handed over
)

// NewPluginDatabases returns the opener for the database owner is connected to.
// ownerDSN is owner's DSN; tenant is bound to the connections as in Config.
func NewPluginDatabases(owner *sql.DB, ownerDSN, tenant string, log *slog.Logger) *PluginDatabases {
	return &PluginDatabases{owner: owner, ownerDSN: ownerDSN, tenant: tenant, log: log}
}

// Open makes sure plugin has its role and schema, then returns a small pool
// logged in as that role. The caller closes it. Safe to repeat. A schema that
// exists but is not the role's is refused with ErrPluginSchemaTaken.
func (d *PluginDatabases) Open(ctx context.Context, plugin, schema string) (*sql.DB, error) {
	role, err := d.provision(ctx, plugin, schema, openOwn)
	if err != nil {
		return nil, err
	}

	dsn, err := AppRoleDSN(d.ownerDSN, role)
	if err != nil {
		return nil, fmt.Errorf("plugin role: %w", err)
	}
	pool, err := openPool(Config{DSN: dsn, Tenant: d.tenant})
	if err != nil {
		return nil, fmt.Errorf("plugin role: open: %w", err)
	}
	pool.SetMaxOpenConns(pluginPoolSize)
	// No idle connections: each one closes after its statement or transaction,
	// so temporary tables, locks and settings never reach the next.
	pool.SetMaxIdleConns(-1)

	var who string
	if err := pool.QueryRowContext(ctx, `SELECT session_user`).Scan(&who); err != nil {
		return nil, errors.Join(fmt.Errorf("plugin role: connect as %s: %w", role, err), pool.Close())
	}
	if who != role {
		return nil, errors.Join(fmt.Errorf("plugin role: connected as %q, want %q", who, role), pool.Close())
	}
	return pool.DB, nil
}

// Create sets up the role and schema of a plugin about to be registered. Any
// schema that is already there is refused with ErrPluginSchemaTaken, even one a
// plugin of the same name left behind: a new plugin gets no old data.
func (d *PluginDatabases) Create(ctx context.Context, plugin, schema string) error {
	_, err := d.provision(ctx, plugin, schema, createNew)
	return err
}

// Adopt hands schema to plugin's role if it was made before plugins had roles,
// or by an older release after a rollback. Call it at start, for plugins that
// are registered by then: a schema nobody is registered for is left alone.
func (d *PluginDatabases) Adopt(ctx context.Context, plugin, schema string) error {
	var exists bool
	if err := d.owner.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&exists); err != nil {
		return fmt.Errorf("plugin role: %w", err)
	}
	if !exists {
		return nil
	}
	_, err := d.provision(ctx, plugin, schema, adoptOld)
	return err
}

// provision sets up the role and its schema and returns the role's name.
func (d *PluginDatabases) provision(ctx context.Context, plugin, schema string, mode provisionMode) (string, error) {
	if len(schema) > maxIdentifier {
		return "", fmt.Errorf("plugin role: schema name %q is longer than %d characters", schema, maxIdentifier)
	}
	_, _, ownerPW, err := dsnCredentials(d.ownerDSN)
	if err != nil {
		return "", fmt.Errorf("plugin role: %w", err)
	}
	var dbName string
	if err := d.owner.QueryRowContext(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		return "", fmt.Errorf("plugin role: %w", err)
	}
	role := PluginRoleName(dbName, plugin)
	return role, d.provisionRole(ctx, plugin, schema, dbName, role, DeriveAppPassword(ownerPW, role), mode)
}

// provisionRole does provision's work in one transaction, all or nothing.
func (d *PluginDatabases) provisionRole(ctx context.Context, plugin, schema, dbName, role, password string, mode provisionMode) error {
	tx, err := d.owner.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("plugin role: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Two replicas starting together must not both create the same role.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, role); err != nil {
		return fmt.Errorf("plugin role: lock: %w", err)
	}
	if err := ensureLoginRole(ctx, tx, "plugin role", role, password); err != nil {
		return err
	}

	// A role can change its own settings, so they are put back every time.
	rid := quoteIdent(role)
	for _, stmt := range []string{
		`ALTER ROLE ` + rid + ` RESET ALL`,
		`ALTER ROLE ` + rid + ` IN DATABASE ` + quoteIdent(dbName) + ` RESET ALL`,
		`ALTER ROLE ` + rid + ` SET search_path TO ` + quoteIdent(schema),
		`ALTER ROLE ` + rid + ` CONNECTION LIMIT ` + strconv.Itoa(pluginRoleConnections),
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("plugin role: %s: %w", stmt, err)
		}
	}

	h := handover{tx: tx, plugin: plugin, schema: schema, role: role, dbName: dbName}
	var canConnect bool
	if err := tx.QueryRowContext(ctx, `
		SELECT has_database_privilege($1, current_database(), 'CONNECT'), rolsuper
		FROM pg_roles WHERE rolname = current_user`, role).Scan(&canConnect, &h.superuser); err != nil {
		return fmt.Errorf("plugin role: %w", err)
	}
	if !canConnect {
		if err := h.exec(ctx, `GRANT CONNECT ON DATABASE `+quoteIdent(dbName)+` TO `+rid); err != nil {
			return err
		}
	}
	// An owner that is no superuser may only give objects to a role it belongs to.
	if !h.superuser {
		if err := h.exec(ctx, `GRANT `+rid+` TO CURRENT_USER`); err != nil {
			return err
		}
	}

	var schemaOwner string
	var ours bool
	err = tx.QueryRowContext(ctx, `
		SELECT pg_get_userbyid(nspowner), pg_get_userbyid(nspowner) = current_user
		FROM pg_namespace WHERE nspname = $1`, schema).Scan(&schemaOwner, &ours)
	moved := 0
	switch {
	case errors.Is(err, sql.ErrNoRows):
		err = h.exec(ctx, `CREATE SCHEMA `+quoteIdent(schema)+` AUTHORIZATION `+rid)
	case err != nil:
		err = fmt.Errorf("plugin role: look up schema: %w", err)
	case mode == createNew:
		err = fmt.Errorf("plugin role: schema %s of %s: %w", schema, schemaOwner, ErrPluginSchemaTaken)
	case schemaOwner != role && (!ours || mode != adoptOld):
		err = fmt.Errorf("plugin role: schema %s belongs to %s, not to plugin %q: %w", schema, schemaOwner, plugin, ErrPluginSchemaTaken)
	case mode == adoptOld:
		moved, err = h.run(ctx, schemaOwner != role)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("plugin role: commit: %w", err)
	}
	if moved > 0 {
		d.log.Info("plugin data handed to the plugin's own role",
			"plugin", plugin, "schema", schema, "role", role, "objects", moved)
	}
	return nil
}

// publicGrants lists what PUBLIC, that is every role of the cluster, may do in
// this database beyond the system schemas: its own connection, the schemas, and
// the functions that run with their owner's power. Plugin schemas are left to
// the plugins that own them.
const publicGrants = `
	WITH core AS (
		SELECT * FROM pg_namespace
		WHERE nspname NOT LIKE 'pg\_%' AND nspname <> 'information_schema' AND nspname NOT LIKE 'plugin\_data\_%'
	), grants AS (
		SELECT format('DATABASE %I', datname) AS target, coalesce(datacl, acldefault('d', datdba)) AS acl
		FROM pg_database WHERE datname = current_database()
		UNION ALL
		SELECT format('SCHEMA %I', nspname), coalesce(nspacl, acldefault('n', nspowner)) FROM core
		UNION ALL
		SELECT format('ROUTINE %I.%I(%s)', core.nspname, p.proname, pg_get_function_identity_arguments(p.oid)),
		       coalesce(p.proacl, acldefault('f', p.proowner))
		FROM pg_proc p JOIN core ON core.oid = p.pronamespace WHERE p.prosecdef
	)
	SELECT a.privilege_type || ' ON ' || target FROM grants, aclexplode(acl) a WHERE a.grantee = 0 ORDER BY 1`

// ClosePublic takes back what every role holds in this database without having
// been given it, so that a role made for a plugin starts with nothing, here and
// in every other tenant's database. The logins that exist and are not a
// plugin's keep what they had, now by name. Safe to repeat on every start.
func (d *PluginDatabases) ClosePublic(ctx context.Context) error {
	tx, err := d.owner.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("plugin role: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('paca close public', 0))`); err != nil {
		return fmt.Errorf("plugin role: lock: %w", err)
	}
	grants, err := queryStrings(ctx, tx, publicGrants)
	if err != nil {
		return fmt.Errorf("plugin role: list public grants: %w", err)
	}
	if len(grants) == 0 {
		return nil
	}
	logins, err := queryStrings(ctx, tx, `
		SELECT rolname FROM pg_roles
		WHERE rolcanlogin AND NOT rolsuper AND rolname <> current_user AND NOT starts_with(rolname, $1)
		ORDER BY 1`, pluginRolePrefix)
	if err != nil {
		return fmt.Errorf("plugin role: list logins: %w", err)
	}
	for _, grant := range grants {
		// Making objects in a core schema is the owner's job alone.
		if !strings.HasPrefix(grant, "CREATE ON SCHEMA ") {
			for _, login := range logins {
				if _, err := tx.ExecContext(ctx, `GRANT `+grant+` TO `+quoteIdent(login)); err != nil {
					return fmt.Errorf("plugin role: keep %s for %s: %w", grant, login, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `REVOKE `+grant+` FROM PUBLIC`); err != nil {
			return fmt.Errorf("plugin role: revoke %s: %w", grant, err)
		}
	}
	// Revoking what one does not own is a warning, not an error: look again.
	left, err := queryStrings(ctx, tx, publicGrants)
	if err != nil {
		return fmt.Errorf("plugin role: list public grants: %w", err)
	}
	if len(left) > 0 {
		return fmt.Errorf("plugin role: every role still holds %s", strings.Join(left, "; "))
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("plugin role: commit: %w", err)
	}
	d.log.Info("database closed to roles that were given nothing", "revoked", grants, "logins_kept", logins)
	return nil
}

// foreignObjects lists, as ALTER statements short of their OWNER TO clause,
// what in schema $1 is not owned by role $2. Sequences that belong to a column
// and types that belong to a table or an array follow their parent.
const foreignObjects = `
	WITH ns AS (SELECT oid FROM pg_namespace WHERE nspname = $1::text),
	     me AS (SELECT oid FROM pg_roles WHERE rolname = $2::text)
	SELECT format('ALTER TABLE %I.%I', $1::text, c.relname)
	FROM pg_class c
	WHERE c.relnamespace = (SELECT oid FROM ns) AND c.relowner <> (SELECT oid FROM me)
	  AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
	  AND NOT (c.relkind = 'S' AND EXISTS (
	      SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid
	      AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a', 'i')))
	UNION ALL
	SELECT format('ALTER ROUTINE %I.%I(%s)', $1::text, p.proname, pg_get_function_identity_arguments(p.oid))
	FROM pg_proc p
	WHERE p.pronamespace = (SELECT oid FROM ns) AND p.proowner <> (SELECT oid FROM me)
	UNION ALL
	SELECT format('ALTER TYPE %I.%I', $1::text, t.typname)
	FROM pg_type t LEFT JOIN pg_class c ON c.oid = t.typrelid
	WHERE t.typnamespace = (SELECT oid FROM ns) AND t.typowner <> (SELECT oid FROM me)
	  AND (t.typtype IN ('d', 'e', 'r') OR (t.typtype = 'c' AND c.relkind = 'c'))`

// outsideTies lists what links schema $1 with the rest of the database: an
// object elsewhere that uses one in the schema, or a foreign key across its
// border. Ownership cannot be handed over while such a link exists.
const outsideTies = `
	WITH ns AS (SELECT oid FROM pg_namespace WHERE nspname = $1::text),
	inside AS (
		SELECT 'pg_class'::regclass AS classid, oid AS objid FROM pg_class WHERE relnamespace = (SELECT oid FROM ns)
		UNION ALL SELECT 'pg_proc'::regclass, oid FROM pg_proc WHERE pronamespace = (SELECT oid FROM ns)
		UNION ALL SELECT 'pg_type'::regclass, oid FROM pg_type WHERE typnamespace = (SELECT oid FROM ns)
	),
	users AS (
		SELECT DISTINCT d.classid, d.objid, coalesce(
			(SELECT tgrelid FROM pg_trigger WHERE d.classid = 'pg_trigger'::regclass AND oid = d.objid),
			(SELECT ev_class FROM pg_rewrite WHERE d.classid = 'pg_rewrite'::regclass AND oid = d.objid),
			(SELECT adrelid FROM pg_attrdef WHERE d.classid = 'pg_attrdef'::regclass AND oid = d.objid),
			(SELECT polrelid FROM pg_policy WHERE d.classid = 'pg_policy'::regclass AND oid = d.objid),
			(SELECT nullif(conrelid, 0) FROM pg_constraint WHERE d.classid = 'pg_constraint'::regclass AND oid = d.objid)
		) AS relid
		FROM pg_depend d JOIN inside i ON d.refclassid = i.classid AND d.refobjid = i.objid
		-- a table's TOAST table lives in pg_toast and is the table's own; a
		-- domain's check is the domain's own
		WHERE NOT (d.classid = 'pg_class'::regclass AND EXISTS (
			SELECT 1 FROM pg_class t WHERE t.oid = d.objid AND t.relkind = 't'))
		AND NOT (d.classid = 'pg_constraint'::regclass AND EXISTS (
			SELECT 1 FROM pg_constraint k JOIN inside o ON o.classid = 'pg_type'::regclass AND o.objid = k.contypid
			WHERE k.oid = d.objid))
	)
	SELECT pg_describe_object(u.classid, u.objid, 0)
	FROM users u LEFT JOIN pg_class c ON c.oid = u.relid
	WHERE CASE WHEN u.relid IS NOT NULL THEN c.relnamespace <> (SELECT oid FROM ns)
	      ELSE (pg_identify_object(u.classid, u.objid, 0)).schema IS DISTINCT FROM $1::text END
	UNION
	SELECT pg_describe_object('pg_constraint'::regclass, k.oid, 0)
	FROM pg_constraint k
	JOIN pg_class a ON a.oid = k.conrelid JOIN pg_class b ON b.oid = k.confrelid
	WHERE k.contype = 'f' AND a.relnamespace <> b.relnamespace
	  AND (SELECT oid FROM ns) IN (a.relnamespace, b.relnamespace)
	ORDER BY 1`

// handover gives a plugin's role whatever in the plugin's existing schema the
// role does not own yet: a schema made before plugins had roles, or one an
// older release worked on after a rollback. Ownership changes, rows do not.
type handover struct {
	tx                           *sql.Tx
	plugin, schema, role, dbName string
	superuser                    bool
}

func (h *handover) exec(ctx context.Context, stmt string) error {
	if _, err := h.tx.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("plugin role: %s: %w", stmt, err)
	}
	return nil
}

// run returns how many objects changed owner.
func (h *handover) run(ctx context.Context, schemaToo bool) (int, error) {
	objects, err := queryStrings(ctx, h.tx, foreignObjects, h.schema, h.role)
	if err != nil {
		return 0, fmt.Errorf("plugin role: list objects of %s: %w", h.schema, err)
	}
	if !schemaToo && len(objects) == 0 {
		return 0, nil
	}
	ties, err := queryStrings(ctx, h.tx, outsideTies, h.schema)
	if err != nil {
		return 0, fmt.Errorf("plugin role: list ties of %s: %w", h.schema, err)
	}
	if len(ties) > 0 {
		return 0, fmt.Errorf("plugin role: schema %s is tied to objects outside it, remove these ties first: %s",
			h.schema, strings.Join(ties, "; "))
	}
	if schemaToo {
		if err := h.claimSchema(ctx); err != nil {
			return 0, err
		}
		objects = append([]string{`ALTER SCHEMA ` + quoteIdent(h.schema)}, objects...)
	}

	// PostgreSQL gives a schema only to a role that could have created it,
	// unless a superuser does the giving. Lent for this transaction alone.
	lend := schemaToo && !h.superuser
	rid, did := quoteIdent(h.role), quoteIdent(h.dbName)
	if lend {
		if err := h.exec(ctx, `GRANT CREATE ON DATABASE `+did+` TO `+rid); err != nil {
			return 0, err
		}
	}
	for _, object := range objects {
		if err := h.exec(ctx, object+` OWNER TO `+rid); err != nil {
			return 0, err
		}
	}
	if lend {
		if err := h.exec(ctx, `REVOKE CREATE ON DATABASE `+did+` FROM `+rid); err != nil {
			return 0, err
		}
	}
	return len(objects), nil
}

// claimSchema refuses an old schema that two installed plugins could claim:
// different names can map to one schema, and nothing records whose it was.
func (h *handover) claimSchema(ctx context.Context) error {
	var registry bool
	if err := h.tx.QueryRowContext(ctx, `SELECT to_regclass('public.plugins') IS NOT NULL`).Scan(&registry); err != nil {
		return fmt.Errorf("plugin role: %w", err)
	}
	if !registry {
		return nil
	}
	others, err := queryStrings(ctx, h.tx, `
		SELECT name FROM public.plugins
		WHERE name <> $1::text AND translate(name, '.-', '__') = translate($1::text, '.-', '__')`, h.plugin)
	if err != nil {
		return fmt.Errorf("plugin role: %w", err)
	}
	if len(others) > 0 {
		return fmt.Errorf("plugin role: schema %s is claimed by %q and %q", h.schema, h.plugin, others)
	}
	return nil
}
