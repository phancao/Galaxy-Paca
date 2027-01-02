package e2e_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Paca-AI/api/internal/bootstrap"
	"github.com/Paca-AI/api/internal/config"
	"github.com/Paca-AI/api/internal/platform/database"
	"github.com/Paca-AI/api/migrations"
)

// SPA-18972: a plugin reads and writes data in its own scope only. These tests
// start the whole application from its environment, the way a deployment does,
// and send statements through a real plugin, so they hold for whatever wiring
// connects the two.

const scopeAppRole = "paca_app_e2e"

// pluginApp is the running application and its owner's view of the database.
type pluginApp struct {
	t       *testing.T
	base    string
	token   string
	owner   *sql.DB
	address string

	wasmDir, frontendDir, mcpDir string
}

// startPluginApp runs the application on a fresh database with extra settings.
// The plugins in installed (name → migration) are registered beforehand, so the
// application loads them as it starts; setup is SQL the owner runs before that.
func startPluginApp(t *testing.T, extra, installed map[string]string, setup ...string) *pluginApp {
	t.Helper()
	app := preparePluginApp(t, extra)
	for plugin, migration := range installed {
		app.place(plugin, map[string]string{"000001.sql": migration})
		app.register(plugin, scopeManifest(plugin), app.hashes(plugin))
	}
	for _, statement := range setup {
		if _, err := app.owner.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	app.start()
	return app
}

// preparePluginApp makes the database and the settings of an application that
// start then runs.
func preparePluginApp(t *testing.T, extra map[string]string) *pluginApp {
	t.Helper()
	outer := newE2EEnv(t) // skips without Docker; its connection creates the database
	name := fmt.Sprintf("scope_%04d", testDBSeq.Add(1))
	if _, err := outer.db.ExecContext(outer.ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = outer.db.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
	})
	dsn := strings.Replace(sharedPGDSN, "/testdb?", "/"+name+"?", 1)
	app := &pluginApp{t: t, wasmDir: t.TempDir(), frontendDir: t.TempDir(), mcpDir: t.TempDir()}

	listener, err := (&net.ListenConfig{}).Listen(outer.ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	app.base, app.address = "http://"+address, address

	// Startup only checks that its bucket exists; this stub says yes.
	storage := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(storage.Close)

	settings := map[string]string{
		"STORAGE_ENDPOINT":          strings.TrimPrefix(storage.URL, "http://"),
		"PORT":                      address[strings.LastIndex(address, ":")+1:],
		"DATABASE_URL":              dsn,
		"REDIS_URL":                 strings.TrimSuffix(sharedRedisURL, "/0") + "/10",
		"JWT_SECRET":                e2eJWTSecret,
		"ADMIN_USERNAME":            "scope-admin",
		"ADMIN_PASSWORD":            "adminpass1",
		"STORAGE_ACCESS_KEY_ID":     "minioadmin",
		"STORAGE_SECRET_ACCESS_KEY": "minioadmin",
		"PLUGINS_WASM_DIR":          app.wasmDir,
		"PLUGINS_FRONTEND_DIR":      app.frontendDir,
		"PLUGINS_MCP_DIR":           app.mcpDir,
	}
	maps.Copy(settings, extra)
	for k, v := range settings {
		t.Setenv(k, v)
	}
	app.owner, err = sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.owner.Close() })
	if err := database.RunMigrationsFSForTenant(app.owner, migrations.FS, extra["OIDC_TENANT"]); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return app
}

// register enters a plugin in the registry as an earlier installation left it.
func (a *pluginApp) register(name string, manifest map[string]any, files map[string]string) {
	a.t.Helper()
	m, errM := json.Marshal(manifest)
	f, errF := json.Marshal(files)
	if err := errors.Join(errM, errF); err != nil {
		a.t.Fatal(err)
	}
	if _, err := a.owner.ExecContext(a.t.Context(), `
		INSERT INTO plugins (id, name, version, manifest, files_sha256, enabled)
		VALUES (gen_random_uuid(), $1, '1.0.0', $2, $3, true)`, name, string(m), string(f)); err != nil {
		a.t.Fatalf("register plugin: %v", err)
	}
}

// start runs the application until the test ends and signs its admin in.
func (a *pluginApp) start() {
	t := a.t
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	// What a named tenant's admin gets instead of ADMIN_PASSWORD (SPA-19262).
	cfg.Admin.NewPassword = func() string { return cfg.Admin.Password }
	server, err := bootstrap.New(cfg)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Run() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		if err := <-stopped; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("server: %v", err)
		}
	})

	for range 200 {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", a.address)
		if err == nil {
			_ = conn.Close()
			resp := login(t.Context(), t, &http.Client{}, a.base, "scope-admin", "adminpass1")
			defer func() { _ = resp.Body.Close() }()
			a.token = cookieValue(resp, "access_token")
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the application did not start listening")
}

// call sends a request as the workspace admin and returns status and body.
func (a *pluginApp) call(method, path string, body any) (int, []byte) {
	a.t.Helper()
	return a.callAs(a.token, method, path, body)
}

// callAs is call with another caller's token; an empty one means nobody.
func (a *pluginApp) callAs(token, method, path string, body any) (int, []byte) {
	a.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, a.base+"/api/v1"+path, jsonBody(a.t, body))
	if err != nil {
		a.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		a.t.Fatal(err)
	}
	return resp.StatusCode, out
}

// place puts the fixture and its migrations where the application looks.
func (a *pluginApp) place(name string, migrations map[string]string) {
	a.t.Helper()
	a.placeWith(name, scopeManifest(name), migrations)
}

// placeWith is place with another manifest than the fixture's usual one.
func (a *pluginApp) placeWith(name string, manifest map[string]any, migrations map[string]string) {
	a.t.Helper()
	wasm, err := os.ReadFile(buildEchoPluginFixture(a.t))
	if err != nil {
		a.t.Fatal(err)
	}
	placeBackend(a.t, a.wasmDir, name, manifest, wasm)
	for file, text := range migrations {
		writeFile(a.t, filepath.Join(a.wasmDir, name, "migrations", file), []byte(text))
	}
}

// hashes lists the plugin's files as they are now.
func (a *pluginApp) hashes(name string) map[string]string {
	a.t.Helper()
	return hashesOf(a.t, name, a.wasmDir, a.frontendDir, a.mcpDir)
}

func scopeManifest(name string) map[string]any {
	routes := []map[string]any{publicRoute(http.MethodGet, "/hello"), publicRoute(http.MethodGet, "/request")}
	for _, path := range []string{"/sql/query", "/sql/exec", "/kv/set", "/kv/get", "/kv/delete", "/config/get"} {
		routes = append(routes, publicRoute(http.MethodPost, path))
	}
	return map[string]any{
		"id": name, "displayName": name, "version": "1.0.0",
		"backend": map[string]any{"wasm": "backend.wasm", "routes": routes},
	}
}

// install installs and enables the fixture under name; returns the status.
func (a *pluginApp) install(name string, migrations map[string]string) (int, []byte) {
	a.t.Helper()
	a.place(name, migrations)
	return a.call(http.MethodPost, "/admin/plugins", map[string]any{
		"name": name, "version": "1.0.0", "enabled": true, "manifest": scopeManifest(name), "files_sha256": a.hashes(name),
	})
}

type pluginAnswer struct {
	OK     bool   `json:"ok"`
	Rows   int    `json:"rows"`
	Error  string `json:"error"`
	Value  string `json:"value"`
	Result struct {
		Rows [][]any `json:"rows"`
	} `json:"result"`
}

// ask calls one of the fixture's data routes.
func (a *pluginApp) ask(plugin, route string, body map[string]any) pluginAnswer {
	a.t.Helper()
	status, out := a.call(http.MethodPost, "/plugins/"+plugin+"/"+route, body)
	var answer pluginAnswer
	if err := json.Unmarshal(out, &answer); err != nil || status != http.StatusOK {
		a.t.Fatalf("%s %s: %d %s (%v)", plugin, route, status, out, err)
	}
	return answer
}

func (a *pluginApp) exec(plugin, statement string, params ...any) pluginAnswer {
	a.t.Helper()
	return a.ask(plugin, "sql/exec", map[string]any{"sql": statement, "params": params})
}

func (a *pluginApp) query(plugin, statement string, params ...any) pluginAnswer {
	a.t.Helper()
	return a.ask(plugin, "sql/query", map[string]any{"sql": statement, "params": params})
}

// strings1 reads one text column as the owner.
func (a *pluginApp) strings1(query string, args ...any) []string {
	a.t.Helper()
	rows, err := a.owner.QueryContext(context.Background(), query, args...)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			a.t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		a.t.Fatal(err)
	}
	return out
}

// schemaFromBefore is what the host made for every plugin, as the owner, before
// plugins had database roles.
func schemaFromBefore(schema string) string {
	return fmt.Sprintf(`
		CREATE SCHEMA %[1]s;
		CREATE TABLE %[1]s.plugin_kv (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '');
		CREATE TABLE %[1]s.plugin_schema_migrations (filename TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW());
		INSERT INTO %[1]s.plugin_kv VALUES ('before', 'kept')`, schema)
}

// orphanSchema holds data of a plugin nobody has registered any more.
const orphanSchema = "plugin_data_com_paca_scope_orphan"

const notesMigration = `
	CREATE TABLE notes (id BIGSERIAL PRIMARY KEY, body TEXT NOT NULL);
	CREATE INDEX notes_body ON notes (body);
	INSERT INTO notes (body) VALUES ('from the migration');`

func TestE2E_PluginReadsAndWritesItsOwnDataOnly(t *testing.T) {
	const one, two = "com.paca.scope-one", "com.paca.scope-two"
	app := startPluginApp(t, map[string]string{"DB_APP_ROLE": scopeAppRole, "PLUGINS_MAX_CALL_DURATION": "10s"},
		map[string]string{one: notesMigration, two: notesMigration},
		schemaFromBefore("plugin_data_com_paca_scope_one"), schemaFromBefore(orphanSchema))

	t.Run("its own tables", func(t *testing.T) {
		if got := app.exec(one, `INSERT INTO notes (body) VALUES ($1)`, "mine"); !got.OK || got.Rows != 1 {
			t.Errorf("insert: %+v", got)
		}
		if got := app.exec(one, `UPDATE notes SET body = $1 WHERE body = $2`, "mine, edited", "mine"); !got.OK || got.Rows != 1 {
			t.Errorf("update: %+v", got)
		}
		got := app.query(one, `SELECT body FROM notes ORDER BY id`)
		if fmt.Sprint(got.Result.Rows) != "[[from the migration] [mine, edited]]" {
			t.Errorf("select: %+v", got)
		}
		got = app.query(one, `INSERT INTO notes (body) VALUES ('returned') RETURNING body`)
		if fmt.Sprint(got.Result.Rows) != "[[returned]]" {
			t.Errorf("insert returning: %+v", got)
		}
		if got := app.exec(one, `DELETE FROM notes WHERE body = 'returned'`); !got.OK || got.Rows != 1 {
			t.Errorf("delete: %+v", got)
		}
	})

	t.Run("its own key-value store", func(t *testing.T) {
		entry := map[string]any{"key": "k", "value": "v"}
		if !app.ask(one, "kv/set", entry).OK {
			t.Error("set failed")
		}
		if got := app.ask(one, "kv/get", entry); got.Value != "v" {
			t.Errorf("get: %+v", got)
		}
		if got := app.ask(two, "kv/get", entry); got.Value != "" {
			t.Errorf("another plugin reads the entry: %+v", got)
		}
		if !app.ask(one, "kv/delete", entry).OK || app.ask(one, "kv/get", entry).Value != "" {
			t.Error("delete failed")
		}
	})

	// Statements that change no row even where they are allowed.
	refused := func(t *testing.T, table, column string) {
		t.Helper()
		if got := app.query(one, `SELECT count(*) FROM `+table); got.OK {
			t.Errorf("reads %s", table)
		}
		for verb, statement := range map[string]string{
			"reads":        `SELECT 1 FROM ` + table + ` WHERE false`,
			"inserts into": `INSERT INTO ` + table + ` SELECT * FROM ` + table + ` WHERE false`,
			"updates":      `UPDATE ` + table + ` SET ` + column + ` = NULL WHERE false`,
			"deletes from": `DELETE FROM ` + table + ` WHERE false`,
		} {
			if got := app.exec(one, statement); got.OK || !strings.Contains(got.Error, "permission denied") {
				t.Errorf("%s %s: %+v", verb, table, got)
			}
		}
	}

	t.Run("no core table", func(t *testing.T) {
		tables := app.strings1(`
			SELECT format('%I.%I %I', n.nspname, c.relname, (
				SELECT attname FROM pg_attribute WHERE attrelid = c.oid AND attnum > 0 AND NOT attisdropped ORDER BY attnum LIMIT 1))
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname NOT LIKE 'pg\_%' AND n.nspname NOT LIKE 'plugin\_data\_%' AND n.nspname <> 'information_schema'
			  AND c.relkind IN ('r', 'p', 'v', 'm', 'f') ORDER BY 1`)
		if len(tables) < 20 {
			t.Fatalf("only %d core tables found", len(tables))
		}
		for _, entry := range tables {
			table, column, _ := strings.Cut(entry, " ")
			refused(t, table, column)
		}
	})

	t.Run("no other plugin's table", func(t *testing.T) {
		for _, table := range []string{"notes", "plugin_kv", "plugin_schema_migrations"} {
			column := map[string]string{"notes": "body", "plugin_kv": "value", "plugin_schema_migrations": "filename"}[table]
			refused(t, "plugin_data_com_paca_scope_two."+table, column)
		}
	})

	t.Run("what it stored before", func(t *testing.T) {
		if got := app.ask(one, "kv/get", map[string]any{"key": "before"}); got.Value != "kept" {
			t.Errorf("%+v", got)
		}
	})

	t.Run("nobody gets data left behind", func(t *testing.T) {
		const state = `SELECT pg_get_userbyid(nspowner) || ' ' || (SELECT string_agg(value, ',') FROM ` + orphanSchema + `.plugin_kv)
			FROM pg_namespace WHERE nspname = '` + orphanSchema + `'`
		before := app.strings1(state)
		refused(t, orphanSchema+".plugin_kv", "value")
		for _, name := range []string{"com.paca.scope-orphan", "com.paca.scope.orphan"} {
			if status, body := app.install(name, nil); status != http.StatusConflict {
				t.Errorf("install %s: %d %s", name, status, body)
			}
		}
		if got := app.strings1(`SELECT name FROM plugins WHERE name LIKE '%orphan'`); len(got) != 0 {
			t.Errorf("registered: %v", got)
		}
		if got := app.strings1(state); fmt.Sprint(got) != fmt.Sprint(before) {
			t.Errorf("the data changed from %v to %v", before, got)
		}
	})

	t.Run("no power beyond its schema", func(t *testing.T) {
		got := app.query(one, `
			SELECT session_user = current_user,
			       (SELECT bool_or(rolsuper OR rolbypassrls OR rolcreaterole OR rolcreatedb OR rolreplication)
			          FROM pg_roles WHERE rolname = session_user),
			       (SELECT count(*) FROM pg_roles WHERE rolname <> session_user AND pg_has_role(session_user, oid, 'MEMBER')),
			       (SELECT string_agg(nspname, ',') FROM pg_namespace
			         WHERE has_schema_privilege(session_user, oid, 'CREATE') AND nspname NOT LIKE 'pg\_temp%'),
			       has_database_privilege(session_user, current_database(), 'CREATE')`)
		if want := "[[true false 0 plugin_data_com_paca_scope_one false]]"; fmt.Sprint(got.Result.Rows) != want {
			t.Errorf("got %v, want %s", got.Result.Rows, want)
		}
	})

	t.Run("no function that runs with another's power", func(t *testing.T) {
		got := app.query(one, `
			SELECT p.oid::regprocedure::text FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE has_function_privilege(session_user, p.oid, 'EXECUTE')
			  AND (p.prosecdef OR n.nspname NOT IN ('pg_catalog', 'information_schema'))
			  AND has_schema_privilege(session_user, n.oid, 'USAGE')`)
		if !got.OK || len(got.Result.Rows) != 0 {
			t.Errorf("it can call %v", got.Result.Rows)
		}
		got = app.query(one, `
			SELECT has_schema_privilege(session_user, 'public', 'USAGE'),
			       has_database_privilege(session_user, current_database(), 'TEMPORARY'),
			       (SELECT count(*) FROM pg_foreign_data_wrapper)`)
		if want := "[[false false 0]]"; fmt.Sprint(got.Result.Rows) != want {
			t.Errorf("got %v, want %s", got.Result.Rows, want)
		}
	})

	t.Run("nothing stays for the next call", func(t *testing.T) {
		if got := app.query(one, `SELECT set_config('statement_timeout', '0', false), pg_advisory_lock(7)::text`); !got.OK {
			t.Fatalf("%+v", got)
		}
		got := app.query(one, `SELECT pg_backend_pid(), (SELECT count(*) FROM pg_locks WHERE locktype = 'advisory')`)
		again := app.query(one, `SELECT pg_backend_pid(), 0`)
		if fmt.Sprint(got.Result.Rows[0][1]) != "0" || got.Result.Rows[0][0] == again.Result.Rows[0][0] {
			t.Errorf("got %v, then %v", got.Result.Rows, again.Result.Rows)
		}
	})

	t.Run("no statement outlives its time", func(t *testing.T) {
		if got := app.query(one, `SELECT set_config('statement_timeout', '0', false), pg_sleep(120)::text`); got.OK {
			t.Errorf("%+v", got)
		}
		for range 100 {
			running := app.strings1(`SELECT query FROM pg_stat_activity WHERE starts_with(usename, 'paca_plugin_') AND state = 'active'
				AND datname = current_database()`)
			if len(running) == 0 {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Error("the statement still runs")
	})

	t.Run("its migrations neither", func(t *testing.T) {
		for i, migration := range []string{
			`CREATE TABLE public.extra (id INT)`,
			`UPDATE public.users SET username = username`,
			`CREATE TABLE copied AS SELECT * FROM public.users`,
			`DELETE FROM plugin_data_com_paca_scope_two.notes`,
			`CREATE EXTENSION dblink`,
		} {
			name := fmt.Sprintf("com.paca.scope-migration%d", i)
			if status, body := app.install(name, map[string]string{"000001.sql": migration}); status == http.StatusCreated {
				t.Errorf("installed with %q", migration)
			} else if status != http.StatusInternalServerError {
				t.Errorf("%q: %d %s", migration, status, body)
			}
			if left := app.strings1(`SELECT name FROM plugins WHERE name = $1`, name); len(left) != 0 {
				t.Errorf("%s is still registered", name)
			}
		}
		if got := app.strings1(`SELECT nspname FROM pg_namespace WHERE nspname LIKE '%scope\_migration%'`); len(got) != 0 {
			t.Errorf("a failed installation left %v", got)
		}
	})

	t.Run("installed, removed, installed again", func(t *testing.T) {
		const name = "com.paca.scope-later"
		if status, body := app.install(name, map[string]string{"000001.sql": notesMigration}); status != http.StatusCreated {
			t.Fatalf("install: %d %s", status, body)
		}
		if got := app.query(name, `SELECT body FROM notes`); fmt.Sprint(got.Result.Rows) != "[[from the migration]]" {
			t.Errorf("the new plugin answers %+v", got)
		}
		id := app.strings1(`SELECT id::text FROM plugins WHERE name = $1`, name)[0]
		if status, body := app.call(http.MethodDelete, "/admin/plugins/"+id, nil); status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", status, body)
		}
		if status, body := app.install(name, nil); status != http.StatusConflict {
			t.Errorf("installed over data left behind: %d %s", status, body)
		}
		if got := app.strings1(`SELECT body FROM plugin_data_com_paca_scope_later.notes`); fmt.Sprint(got) != "[from the migration]" {
			t.Errorf("the data left behind is now %v", got)
		}
	})
}

// vortexLogin is what makes Vortex the source of identity; the password door
// stays open only so that the test's admin can get in.
func vortexLogin(extra map[string]string) map[string]string {
	env := map[string]string{
		"OIDC_ISSUER":                    "https://portal.example.test",
		"OIDC_CLIENT_ID":                 "paca",
		"OIDC_CLIENT_SECRET":             "e2e-client-secret",
		"OIDC_REDIRECT_URL":              "https://paca.example.test/callback",
		"OIDC_TENANT":                    "scope",
		"AUTH_LOCAL_LOGIN_ENABLED":       "true",
		"GALAXY_INTERNAL_SERVICE_SECRET": "e2e-service-secret",
	}
	maps.Copy(env, extra)
	return env
}

func TestE2E_PlatformDecidesWhichPluginsRun(t *testing.T) {
	const name = "com.paca.scope-managed"
	app := startPluginApp(t, vortexLogin(map[string]string{"DB_APP_ROLE": scopeAppRole}), map[string]string{name: notesMigration})
	id := app.strings1(`SELECT id::text FROM plugins`)[0]
	if status, body := app.call(http.MethodGet, "/plugins/"+name+"/hello", nil); status != http.StatusOK {
		t.Errorf("a plugin that was on before does not run: %d %s", status, body)
	}

	on, off := true, false
	for _, c := range []struct {
		what, method, path string
		body               any
	}{
		{"install", http.MethodPost, "/admin/plugins", map[string]any{"name": "com.paca.x", "version": "1.0.0", "manifest": scopeManifest("com.paca.x")}},
		{"install from the catalog", http.MethodPost, "/admin/plugins/marketplace/install", map[string]any{"name": "com.paca.x"}},
		{"upgrade", http.MethodPost, "/admin/plugins/" + id + "/upgrade", nil},
		{"enable", http.MethodPatch, "/admin/plugins/" + id, map[string]any{"enabled": on}},
		{"change the manifest", http.MethodPatch, "/admin/plugins/" + id, map[string]any{"manifest": scopeManifest(name)}},
		{"change the version while turning off", http.MethodPatch, "/admin/plugins/" + id, map[string]any{"enabled": off, "version": "2.0.0"}},
		{"delete", http.MethodDelete, "/admin/plugins/" + id, nil},
	} {
		status, body := app.call(c.method, c.path, c.body)
		if status != http.StatusForbidden || !strings.Contains(string(body), "PLUGIN_MANAGED_BY_PLATFORM") {
			t.Errorf("%s: %d %s", c.what, status, body)
		}
	}
	if got := app.strings1(`SELECT name || ' ' || version || ' ' || enabled FROM plugins`); fmt.Sprint(got) != "["+name+" 1.0.0 true]" {
		t.Errorf("registered plugins changed: %v", got)
	}

	if status, body := app.call(http.MethodPatch, "/admin/plugins/"+id, map[string]any{"enabled": off}); status != http.StatusOK {
		t.Errorf("turn off: %d %s", status, body)
	}
}

func TestE2E_NoPluginRunsWithoutItsOwnDatabaseRole(t *testing.T) {
	const name, before = "com.paca.scope-norole", "com.paca.scope-before"
	app := startPluginApp(t, vortexLogin(map[string]string{"PLUGINS_ADMIN_INSTALL": "true", "DB_APP_ROLE": ""}),
		map[string]string{before: notesMigration})
	if status, body := app.call(http.MethodGet, "/plugins/"+before+"/hello", nil); status == http.StatusOK {
		t.Errorf("a plugin that was on before runs: %s", body)
	}
	if got := app.strings1(`SELECT nspname FROM pg_namespace WHERE nspname LIKE 'plugin\_data\_%'`); len(got) != 0 {
		t.Errorf("schemas were made: %v", got)
	}
	if status, body := app.install(name, nil); status != http.StatusInternalServerError {
		t.Errorf("install: %d %s", status, body)
	}
	if status, _ := app.call(http.MethodGet, "/plugins/"+name+"/hello", nil); status != http.StatusNotFound {
		t.Errorf("the plugin answers: %d", status)
	}
	// The platform opened installation here, but pinned no catalog.
	status, body := app.call(http.MethodPost, "/admin/plugins/marketplace/install", map[string]any{"name": name})
	if status != http.StatusBadRequest || !strings.Contains(string(body), "not pinned") {
		t.Errorf("install from an unpinned catalog: %d %s", status, body)
	}
}
