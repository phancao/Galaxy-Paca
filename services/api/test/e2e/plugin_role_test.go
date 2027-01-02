package e2e_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"github.com/Paca-AI/api/internal/platform/database"
)

// SPA-18972: what happens to a plugin's database schema — one made before
// plugins had roles, one an older release worked on, one that cannot be told
// apart or is tied to other data.

const (
	rolePlugin = "com.paca.role-test"
	roleSchema = "plugin_data_com_paca_role_test"
)

// oldSchema is a plugin schema as the owner used to create it, with one of
// every kind of object and a row to keep.
const oldSchema = `
	CREATE SCHEMA ` + roleSchema + `;
	SET search_path TO ` + roleSchema + `;
	CREATE TYPE mood AS ENUM ('good', 'bad');
	CREATE TYPE pair AS (a INT, b INT);
	CREATE DOMAIN short AS TEXT CHECK (length(VALUE) < 20);
	CREATE TABLE kept (id BIGSERIAL PRIMARY KEY, n INT GENERATED ALWAYS AS IDENTITY, body short, m mood);
	CREATE TABLE child (kept_id BIGINT REFERENCES kept (id) ON DELETE CASCADE);
	CREATE SEQUENCE loose;
	CREATE FUNCTION twice(x INT) RETURNS INT LANGUAGE sql AS 'SELECT x * 2';
	CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
	CREATE TRIGGER touched BEFORE UPDATE ON kept FOR EACH ROW EXECUTE FUNCTION touch();
	CREATE FUNCTION runs_as() RETURNS TEXT LANGUAGE sql SECURITY DEFINER AS 'SELECT current_user::text';
	CREATE VIEW seen AS SELECT id, twice(1) AS two FROM kept;
	INSERT INTO kept (body, m) VALUES ('old row', 'good');
	RESET search_path;`

type roleDB struct {
	t     *testing.T
	name  string
	owner *sql.DB
	opens *database.PluginDatabases
}

func newRoleDB(t *testing.T) *roleDB {
	t.Helper()
	outer := newE2EEnv(t)
	d := &roleDB{t: t, name: fmt.Sprintf("roles_%04d", testDBSeq.Add(1))}
	if _, err := outer.db.ExecContext(outer.ctx, `CREATE DATABASE `+d.name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = outer.db.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+d.name+` WITH (FORCE)`)
	})
	d.connect(strings.Replace(sharedPGDSN, "/testdb?", "/"+d.name+"?", 1))
	return d
}

func (d *roleDB) connect(dsn string) {
	d.t.Helper()
	owner, err := sql.Open("pgx", dsn)
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { _ = owner.Close() })
	d.owner = owner
	d.opens = database.NewPluginDatabases(owner, dsn, "roles", slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func (d *roleDB) run(statement string) {
	d.t.Helper()
	if _, err := d.owner.ExecContext(context.Background(), statement); err != nil {
		d.t.Fatalf("%s: %v", statement, err)
	}
}

// start does for one registered plugin what the application does as it starts.
func (d *roleDB) start(plugin, schema string) (*sql.DB, error) {
	d.t.Helper()
	if err := d.opens.Adopt(context.Background(), plugin, schema); err != nil {
		return nil, err
	}
	return d.open(plugin, schema)
}

func (d *roleDB) open(plugin, schema string) (*sql.DB, error) {
	d.t.Helper()
	db, err := d.opens.Open(context.Background(), plugin, schema)
	if err == nil {
		d.t.Cleanup(func() { _ = db.Close() })
	}
	return db, err
}

// owners lists the distinct owners of the schema and of everything in it.
func (d *roleDB) owners() string {
	d.t.Helper()
	var out sql.NullString
	if err := d.owner.QueryRowContext(context.Background(), `
		WITH ns AS (SELECT oid, nspowner FROM pg_namespace WHERE nspname = $1)
		SELECT string_agg(DISTINCT pg_get_userbyid(o), ',') FROM (
			SELECT nspowner FROM ns
			UNION ALL SELECT relowner FROM pg_class WHERE relnamespace = (SELECT oid FROM ns)
			UNION ALL SELECT proowner FROM pg_proc WHERE pronamespace = (SELECT oid FROM ns)
			UNION ALL SELECT typowner FROM pg_type WHERE typnamespace = (SELECT oid FROM ns)
		) x(o)`, roleSchema).Scan(&out); err != nil {
		d.t.Fatal(err)
	}
	return out.String
}

func (d *roleDB) checkWorks(db *sql.DB) {
	d.t.Helper()
	ctx := context.Background()
	var body string
	var two int
	if err := db.QueryRowContext(ctx, `SELECT k.body, s.two FROM `+roleSchema+`.kept k JOIN `+roleSchema+`.seen s USING (id)
		WHERE k.body = 'old row'`).Scan(&body, &two); err != nil || two != 2 {
		d.t.Errorf("old row: %q %d %v", body, two, err)
	}
	var session, definer string
	if err := db.QueryRowContext(ctx, `SELECT session_user, `+roleSchema+`.runs_as()`).Scan(&session, &definer); err != nil || session != definer {
		d.t.Errorf("a function of the plugin runs as %q, not %q (%v)", definer, session, err)
	}
	for _, statement := range []string{
		`INSERT INTO ` + roleSchema + `.kept (body, m) VALUES ('new row', 'bad')`,
		`UPDATE ` + roleSchema + `.kept SET m = 'good' WHERE body = 'new row'`,
		`DELETE FROM ` + roleSchema + `.kept WHERE body = 'new row'`,
		`ALTER TABLE ` + roleSchema + `.kept ADD COLUMN later INT`,
		`ALTER TABLE ` + roleSchema + `.kept DROP COLUMN later`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			d.t.Errorf("%s: %v", statement, err)
		}
	}
}

func TestE2E_PluginRole_TakesOverAnExistingSchema(t *testing.T) {
	d := newRoleDB(t)
	d.run(oldSchema)
	role := database.PluginRoleName(d.name, rolePlugin)
	if _, err := d.open(rolePlugin, roleSchema); !errors.Is(err, database.ErrPluginSchemaTaken) {
		t.Errorf("a schema that was not handed over: %v", err)
	}
	for range 2 { // the second start finds nothing left to do
		db, err := d.start(rolePlugin, roleSchema)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.owners(); got != role {
			t.Errorf("owners = %s, want %s", got, role)
		}
		d.checkWorks(db)
	}

	// Back to an older release: the owner takes the schema again and works on
	// it. Forward again: the plugin's role gets all of it back.
	d.run(`REASSIGN OWNED BY ` + role + ` TO CURRENT_USER`)
	if got := d.owners(); got == role {
		t.Fatal("nothing was given back")
	}
	d.run(`CREATE TABLE ` + roleSchema + `.made_meanwhile (id BIGSERIAL)`)
	db, err := d.start(rolePlugin, roleSchema)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.owners(); got != role {
		t.Errorf("owners = %s, want %s", got, role)
	}
	d.checkWorks(db)
}

// A managed PostgreSQL gives out an owner that can create roles but is no
// superuser.
func TestE2E_PluginRole_OwnerWithoutSuperuser(t *testing.T) {
	d := newRoleDB(t)
	owner := "owner_" + d.name
	d.run(`CREATE ROLE ` + owner + ` LOGIN CREATEROLE PASSWORD 'owner-pw'`)
	d.run(`ALTER DATABASE ` + d.name + ` OWNER TO ` + owner)
	u, err := url.Parse(strings.Replace(sharedPGDSN, "/testdb?", "/"+d.name+"?", 1))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(owner, "owner-pw")
	d.connect(u.String())
	d.run(oldSchema)

	role := database.PluginRoleName(d.name, rolePlugin)
	for range 2 {
		db, err := d.start(rolePlugin, roleSchema)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.owners(); got != role {
			t.Errorf("owners = %s, want %s", got, role)
		}
		d.checkWorks(db)
		if _, err := db.ExecContext(context.Background(), `CREATE SCHEMA another`); err == nil {
			t.Error("the plugin's role can create schemas")
		}
	}
	if _, err := d.open("com.paca.brand-new", "plugin_data_com_paca_brand_new"); err != nil {
		t.Errorf("a new plugin: %v", err)
	}
}

func TestE2E_PluginRole_RefusesASchemaItCannotHaveAlone(t *testing.T) {
	for name, tie := range map[string]string{
		"foreign key out of it": `ALTER TABLE ` + roleSchema + `.kept ADD COLUMN o INT REFERENCES public.outside (id)`,
		"foreign key into it":   `ALTER TABLE public.outside ADD COLUMN k BIGINT REFERENCES ` + roleSchema + `.kept (id)`,
		"trigger elsewhere":     `CREATE TRIGGER t BEFORE UPDATE ON public.outside FOR EACH ROW EXECUTE FUNCTION ` + roleSchema + `.touch()`,
		"view elsewhere":        `CREATE VIEW public.peek AS SELECT body FROM ` + roleSchema + `.kept`,
		"default elsewhere":     `ALTER TABLE public.outside ALTER COLUMN id SET DEFAULT ` + roleSchema + `.twice(1)`,
		"function elsewhere":    `CREATE FUNCTION public.f(` + roleSchema + `.mood) RETURNS INT LANGUAGE sql AS 'SELECT 1'`,
	} {
		t.Run(name, func(t *testing.T) {
			d := newRoleDB(t)
			d.run(`CREATE TABLE public.outside (id INT PRIMARY KEY)`)
			d.run(oldSchema)
			d.run(tie)
			before := d.owners()
			if _, err := d.start(rolePlugin, roleSchema); err == nil || !strings.Contains(err.Error(), "tied to objects outside") {
				t.Errorf("err = %v", err)
			}
			if got := d.owners(); got != before {
				t.Errorf("owners changed from %s to %s", before, got)
			}
		})
	}
}

func TestE2E_PluginRole_OneSchemaOnePlugin(t *testing.T) {
	d := newRoleDB(t)
	// Both names map to the same schema.
	const first, second = "com.paca.role-test", "com.paca.role.test"
	d.run(`CREATE TABLE public.plugins (name TEXT)`)
	d.run(`INSERT INTO public.plugins VALUES ('` + first + `'), ('` + second + `'), ('com.paca.other')`)
	d.run(oldSchema)
	for _, plugin := range []string{first, second} {
		if _, err := d.start(plugin, roleSchema); err == nil || !strings.Contains(err.Error(), "claimed by") {
			t.Errorf("%s: %v", plugin, err)
		}
	}
	d.run(`DELETE FROM public.plugins WHERE name = '` + second + `'`)
	if _, err := d.start(first, roleSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := d.start(second, roleSchema); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Errorf("the other plugin got the schema: %v", err)
	}
	long := "plugin_data_" + strings.Repeat("x", 60)
	if _, err := d.open("com.paca.long", long); err == nil {
		t.Error("a schema name PostgreSQL would cut short was accepted")
	}
}

// Two installations at once: PostgreSQL gives the schema to one of them.
func TestE2E_PluginRole_OneSchemaOnePlugin_AtOnce(t *testing.T) {
	d := newRoleDB(t)
	names := []string{"com.paca.role-test", "com.paca.role.test", "com.paca-role.test", "com.paca-role-test"}
	errs := make(chan error, len(names))
	for _, name := range names {
		go func() {
			db, err := d.opens.Open(context.Background(), name, roleSchema)
			if err == nil {
				_ = db.Close()
			}
			errs <- err
		}()
	}
	won := 0
	for range names {
		if err := <-errs; err == nil {
			won++
		}
	}
	if won != 1 {
		t.Errorf("%d plugins got the schema, want 1", won)
	}
	if owner := d.owners(); !strings.HasPrefix(owner, "paca_plugin_") || strings.Contains(owner, ",") {
		t.Errorf("owners = %s", owner)
	}
}

// What a plugin does to its own role does not last.
func TestE2E_PluginRole_SettingsArePutBack(t *testing.T) {
	d := newRoleDB(t)
	db, err := d.open(rolePlugin, roleSchema)
	if err != nil {
		t.Fatal(err)
	}
	role := database.PluginRoleName(d.name, rolePlugin)
	for _, statement := range []string{
		`ALTER ROLE ` + role + ` SET search_path TO public`,
		`ALTER ROLE ` + role + ` IN DATABASE ` + d.name + ` SET statement_timeout TO 0`,
		`ALTER ROLE ` + role + ` PASSWORD 'another'`,
	} {
		if _, err := db.ExecContext(context.Background(), statement); err != nil && !strings.Contains(statement, "PASSWORD") {
			// After its password changed the pool could not connect again.
			t.Fatalf("%s: %v", statement, err)
		}
	}
	db, err = d.open(rolePlugin, roleSchema)
	if err != nil {
		t.Fatal(err)
	}
	var path, settings string
	var limit int
	if err := db.QueryRowContext(context.Background(), `
		SELECT current_setting('search_path'), rolconnlimit,
		       (SELECT coalesce(string_agg(array_to_string(setconfig, ' '), '; '), '') FROM pg_db_role_setting s WHERE s.setrole = r.oid)
		FROM pg_roles r WHERE rolname = session_user`).Scan(&path, &limit, &settings); err != nil {
		t.Fatal(err)
	}
	if path != roleSchema || limit != 8 || settings != "search_path="+roleSchema {
		t.Errorf("search_path %q, connection limit %d, settings %q", path, limit, settings)
	}
}

// Roles belong to the whole cluster, tenants' databases stand side by side in
// it: a plugin's role enters its own only, everyone else enters as before.
func TestE2E_PluginRole_StaysInItsTenantDatabase(t *testing.T) {
	ctx := context.Background()
	one, two := newRoleDB(t), newRoleDB(t)
	bridge := "bridge_" + one.name
	one.run(`CREATE ROLE ` + bridge + ` LOGIN PASSWORD 'bridge-pw'`)
	for _, d := range []*roleDB{one, two} {
		d.run(`CREATE FUNCTION public.strong() RETURNS INT LANGUAGE sql SECURITY DEFINER AS 'SELECT 1'`)
		for range 2 {
			if err := d.opens.ClosePublic(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, d := range []*roleDB{one, two} {
		if _, err := d.open(rolePlugin, roleSchema); err != nil {
			t.Fatal(err)
		}
	}
	role := database.PluginRoleName(one.name, rolePlugin)
	if role == database.PluginRoleName(two.name, rolePlugin) {
		t.Fatal("both tenants share one role")
	}
	rights := func(d *roleDB, role string) (got string) {
		t.Helper()
		if err := d.owner.QueryRowContext(ctx, `
			SELECT concat_ws(' ', has_database_privilege($1, current_database(), 'CONNECT'),
				has_schema_privilege($1, 'public', 'USAGE'), has_schema_privilege($1, 'public', 'CREATE'),
				has_function_privilege($1, 'public.strong()', 'EXECUTE'))`, role).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, c := range []struct {
		what string
		d    *roleDB
		role string
		want string
	}{
		{"the plugin's role at home", one, role, "t f f f"},
		{"the plugin's role at another tenant", two, role, "f f f f"},
		{"another login at home", one, bridge, "t t f t"},
		{"another login at the other tenant", two, bridge, "t t f t"},
	} {
		if got := rights(c.d, c.role); got != c.want {
			t.Errorf("%s: %s, want %s (connect, use public, create in public, call)", c.what, got, c.want)
		}
	}
}
