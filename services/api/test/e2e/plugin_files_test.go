package e2e_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Paca-AI/api/internal/bootstrap"
	"github.com/Paca-AI/api/internal/config"
)

// SPA-19043: only the files that were installed are loaded.

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, data, 0o644)); err != nil {
		t.Fatal(err)
	}
}

// placeBackend puts a plugin's module and plugin.json into the backend store.
func placeBackend(t *testing.T, root, name string, manifest map[string]any, wasm []byte) {
	t.Helper()
	text, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, name, "backend.wasm"), wasm)
	writeFile(t, filepath.Join(root, name, "plugin.json"), text)
}

// hashesOf lists the SHA-256 of every file of a plugin in the three stores,
// worked out here and not by the code under test.
func hashesOf(t *testing.T, name, backend, frontend, mcp string) map[string]string {
	t.Helper()
	hashes := map[string]string{}
	for part, root := range map[string]string{"backend/": backend, "frontend/": frontend, "mcp/": mcp} {
		if root == "" {
			continue
		}
		dir := filepath.Join(root, name)
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			sum := sha256.Sum256(data)
			hashes[part+filepath.ToSlash(strings.TrimPrefix(path, dir+string(filepath.Separator)))] = hex.EncodeToString(sum[:])
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return hashes
}

// scriptDigest is what the operator's script prints for the plugin's files.
func (a *pluginApp) scriptDigest(name string) string {
	a.t.Helper()
	out, err := exec.CommandContext(a.t.Context(), "bash", "../../../../scripts/plugin-files-sha256.sh", "--digest",
		filepath.Join(a.wasmDir, name), filepath.Join(a.frontendDir, name), filepath.Join(a.mcpDir, name)).Output()
	if err != nil {
		a.t.Fatalf("plugin-files-sha256.sh: %v", err)
	}
	return strings.TrimSpace(string(out))
}

type listedPlugin struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	LoadError string `json:"load_error"`
	MCPSHA256 string `json:"mcp_sha256"`
}

func (a *pluginApp) listed(token string) map[string]listedPlugin {
	a.t.Helper()
	status, body := a.callAs(token, http.MethodGet, "/plugins", nil)
	var list struct {
		Data struct {
			Plugins []listedPlugin `json:"plugins"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil || status != http.StatusOK {
		a.t.Fatalf("list plugins: %d %s (%v)", status, body, err)
	}
	out := map[string]listedPlugin{}
	for _, p := range list.Data.Plugins {
		out[p.Name] = p
	}
	return out
}

// fullManifest is the fixture's manifest with a web part and an MCP part.
func fullManifest(name string) map[string]any {
	manifest := scopeManifest(name)
	manifest["frontend"] = map[string]any{"remoteEntryUrl": "/plugins/" + name + "/assets/remoteEntry.js"}
	manifest["mcp"] = map[string]any{"remoteEntryUrl": "/plugins-mcp/" + name + "/mcp.js"}
	return manifest
}

func (a *pluginApp) placeFull(name string) {
	a.t.Helper()
	a.placeWith(name, fullManifest(name), map[string]string{"000001.sql": notesMigration})
	writeFile(a.t, filepath.Join(a.frontendDir, name, "assets/remoteEntry.js"), []byte("export {}"))
	writeFile(a.t, filepath.Join(a.mcpDir, name, "mcp.js"), []byte("export default {}"))
}

// flipByte changes one byte in the middle of a file.
func flipByte(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 1
	writeFile(t, path, data)
}

func TestE2E_PluginFilesAreCheckedAtStart(t *testing.T) {
	const prefix = "com.paca.files-"
	pinned := map[string]string{"pinned": "", "pinned-wrong": strings.Repeat("ab", 32)}
	pins := []string{}
	app := preparePluginApp(t, map[string]string{"DB_APP_ROLE": scopeAppRole})
	in := func(root string, parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }

	// Each plugin is registered with the hashes of its files, then changed.
	cases := map[string]struct {
		change func(name string)
		says   string // part of what the administrator reads; "" = it is loaded
	}{
		"intact":        {func(string) {}, ""},
		"module":        {func(n string) { flipByte(t, in(app.wasmDir, n, "backend.wasm")) }, "backend/backend.wasm"},
		"manifest-file": {func(n string) { flipByte(t, in(app.wasmDir, n, "plugin.json")) }, "backend/plugin.json"},
		"migration":     {func(n string) { flipByte(t, in(app.wasmDir, n, "migrations", "000001.sql")) }, "migrations/000001.sql"},
		"new-migration": {func(n string) {
			writeFile(t, in(app.wasmDir, n, "migrations", "000002.sql"), []byte("SELECT 1"))
		}, "migrations/000002.sql"},
		"web":     {func(n string) { flipByte(t, in(app.frontendDir, n, "assets", "remoteEntry.js")) }, "frontend/assets/remoteEntry.js"},
		"new-web": {func(n string) { writeFile(t, in(app.frontendDir, n, "more.js"), []byte("1")) }, "frontend/more.js"},
		"web-link": {func(n string) {
			if err := os.Symlink(in(app.frontendDir, n, "assets"), in(app.frontendDir, n, "link")); err != nil {
				t.Fatal(err)
			}
		}, "not a plain file"},
		"mcp":     {func(n string) { flipByte(t, in(app.mcpDir, n, "mcp.js")) }, "mcp/mcp.js"},
		"missing": {func(n string) { _ = os.Remove(in(app.mcpDir, n, "mcp.js")) }, "mcp/mcp.js"},
		"registered-manifest": {func(n string) {
			app.strings1(`UPDATE plugins SET manifest = jsonb_set(manifest, '{backend,allowedOutboundDomains}', '["*"]') WHERE name = $1 RETURNING name`, n)
		}, "registered manifest"},
		"no-hashes":    {func(string) {}, "on record"},
		"pinned":       {func(string) {}, ""},
		"pinned-wrong": {func(string) {}, "pinned"},
	}
	for short, c := range cases {
		name := prefix + short
		app.placeFull(name)
		files := app.hashes(name)
		if sum, isPin := pinned[short]; isPin || short == "no-hashes" {
			files = map[string]string{}
			if isPin && sum == "" {
				sum = app.scriptDigest(name)
			}
			if isPin {
				pins = append(pins, name+"="+sum)
			}
		}
		app.register(name, fullManifest(name), files)
		c.change(name)
	}
	t.Setenv("PLUGINS_FILES_SHA256", strings.Join(pins, ","))

	check := func() string {
		t.Helper()
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := bootstrap.CheckPlugins(t.Context(), cfg, &out); err != nil {
			t.Fatalf("plugins check: %v", err)
		}
		return out.String()
	}
	t.Run("the preview tells before the start", func(t *testing.T) {
		out := check()
		if loaded, off := strings.Count(out, "these files are loaded"), strings.Count(out, "NOT loaded"); loaded != 2 || off != len(cases)-2 {
			t.Errorf("%d to be loaded and %d not:\n%s", loaded, off, out)
		}
		if digest := app.scriptDigest(prefix + "no-hashes"); !strings.Contains(out, "files on this server  "+digest) {
			t.Errorf("the script's digest %s is not in the preview", digest)
		}
		if got := app.strings1(`SELECT nspname FROM pg_namespace WHERE nspname LIKE 'plugin\_data\_%'`); len(got) != 0 {
			t.Errorf("the preview made %v", got)
		}
	})
	t.Run("the preview reads a database that has no hashes yet", func(t *testing.T) {
		app.strings1(`ALTER TABLE plugins RENAME COLUMN files_sha256 TO files_later`)
		out := check()
		app.strings1(`ALTER TABLE plugins RENAME COLUMN files_later TO files_sha256`)
		if loaded := strings.Count(out, "these files are loaded"); loaded != 1 {
			t.Errorf("%d to be loaded, want the pinned one:\n%s", loaded, out)
		}
	})

	app.start()
	member := app.member("files-member")
	forAdmin, forMember := app.listed(app.token), app.listed(member)
	for short, c := range cases {
		t.Run(short, func(t *testing.T) {
			name := prefix + short
			status, body := app.call(http.MethodGet, "/plugins/"+name+"/hello", nil)
			schema := "plugin_data_" + strings.NewReplacer(".", "_", "-", "_").Replace(name)
			migrated := app.strings1(`SELECT tablename FROM pg_tables WHERE schemaname = $1 AND tablename = 'notes'`, schema)
			admin, other := forAdmin[name], forMember[name]
			if c.says == "" {
				if status != http.StatusOK || len(migrated) != 1 || !admin.Enabled || !other.Enabled || admin.LoadError != "" {
					t.Errorf("not loaded: %d %s, migrated %v, listed %+v", status, body, migrated, admin)
				}
				if want := app.hashes(name)["mcp/mcp.js"]; other.MCPSHA256 != want {
					t.Errorf("hash of the MCP part: %q, want %q", other.MCPSHA256, want)
				}
				return
			}
			if status == http.StatusOK {
				t.Error("it runs")
			}
			if len(migrated) != 0 {
				t.Error("its migrations ran")
			}
			if admin.Enabled || other.Enabled {
				t.Error("its web and MCP parts are offered")
			}
			if !strings.Contains(admin.LoadError, c.says) || !strings.Contains(admin.LoadError, name) {
				t.Errorf("the administrator reads %q, want %q in it", admin.LoadError, c.says)
			}
			if other.LoadError != "" || other.MCPSHA256 != "" {
				t.Errorf("others read %+v", other)
			}
		})
	}
}

func TestE2E_PluginFilesAreCheckedAtInstallation(t *testing.T) {
	app := startPluginApp(t, map[string]string{"DB_APP_ROLE": scopeAppRole}, nil)
	install := func(name string, manifest map[string]any, more map[string]any) (int, string) {
		t.Helper()
		request := map[string]any{"name": name, "version": "1.0.0", "enabled": true, "manifest": manifest}
		maps.Copy(request, more)
		status, body := app.call(http.MethodPost, "/admin/plugins", request)
		return status, string(body)
	}
	expect := func(t *testing.T, status int, body string, code string) {
		t.Helper()
		if status != http.StatusConflict || !strings.Contains(body, code) {
			t.Errorf("%d %s, want 409 %s", status, body, code)
		}
	}

	t.Run("without the right hashes nothing is installed", func(t *testing.T) {
		const name = "com.paca.files-install"
		app.placeFull(name)
		wrong := app.hashes(name)
		wrong["backend/backend.wasm"] = strings.Repeat("ab", 32)
		for _, files := range []map[string]string{nil, wrong} {
			status, body := install(name, fullManifest(name), map[string]any{"files_sha256": files})
			expect(t, status, body, "PLUGIN_FILES_NOT_VERIFIED")
		}
		if got := app.strings1(`SELECT name FROM plugins UNION SELECT nspname FROM pg_namespace WHERE nspname LIKE 'plugin\_data\_%'`); len(got) != 0 {
			t.Errorf("left behind: %v", got)
		}
		if status, body := install(name, fullManifest(name), map[string]any{"files_sha256": app.hashes(name)}); status != http.StatusCreated {
			t.Fatalf("with the right hashes: %d %s", status, body)
		}
	})

	t.Run("turning it on again checks again", func(t *testing.T) {
		const name = "com.paca.files-install"
		path := "/admin/plugins/" + app.listed(app.token)[name].ID
		if status, body := app.call(http.MethodPatch, path, map[string]any{"enabled": false}); status != http.StatusOK {
			t.Fatalf("turn off: %d %s", status, body)
		}
		module := filepath.Join(app.wasmDir, name, "backend.wasm")
		flipByte(t, module)
		status, body := app.call(http.MethodPatch, path, map[string]any{"enabled": true})
		expect(t, status, string(body), "PLUGIN_FILES_NOT_VERIFIED")
		if status, _ := app.call(http.MethodGet, "/plugins/"+name+"/hello", nil); status == http.StatusOK {
			t.Error("it runs")
		}
		flipByte(t, module)
		if status, body := app.call(http.MethodPatch, path, map[string]any{"enabled": true}); status != http.StatusOK {
			t.Errorf("with its own file back: %d %s", status, body)
		}
	})

	t.Run("outbound hosts need approval, and so do further ones", func(t *testing.T) {
		const name = "com.paca.files-outbound"
		with := func(domains ...string) map[string]any {
			manifest := scopeManifest(name)
			manifest["backend"].(map[string]any)["allowedOutboundDomains"] = domains
			app.placeWith(name, manifest, nil)
			return manifest
		}
		manifest := with("api.example.test")
		files := app.hashes(name)
		status, body := install(name, manifest, map[string]any{"files_sha256": files})
		expect(t, status, body, "PLUGIN_OUTBOUND_NOT_APPROVED")
		if !strings.Contains(body, `"outbound_domains":["api.example.test"]`) {
			t.Errorf("the answer does not list the host: %s", body)
		}
		approved := map[string]any{"files_sha256": files, "approved_outbound_domains": []string{"api.example.test"}}
		if status, body := install(name, manifest, approved); status != http.StatusCreated {
			t.Fatalf("approved: %d %s", status, body)
		}

		path := "/admin/plugins/" + app.listed(app.token)[name].ID
		wider := with("api.example.test", "*")
		change := map[string]any{"manifest": wider, "files_sha256": app.hashes(name)}
		status, answer := app.call(http.MethodPatch, path, change)
		expect(t, status, string(answer), "PLUGIN_OUTBOUND_NOT_APPROVED")
		if !strings.Contains(string(answer), `"outbound_domains":["*"]`) {
			t.Errorf("the answer does not list only the new host: %s", answer)
		}
		change["approved_outbound_domains"] = []string{"*"}
		if status, answer := app.call(http.MethodPatch, path, change); status != http.StatusOK {
			t.Errorf("approved: %d %s", status, answer)
		}
	})
}
