package e2e_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type webAnswer struct {
	status int
	header http.Header
	body   string
}

// web asks for a file of a plugin's web part the way a browser does.
func (a *pluginApp) web(method, path string, header map[string]string) webAnswer {
	a.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, a.base+"/plugins/"+path, nil)
	if err != nil {
		a.t.Fatal(err)
	}
	for key, value := range header {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		a.t.Fatal(err)
	}
	return webAnswer{resp.StatusCode, resp.Header, string(body)}
}

// SPA-19088: a browser gets the web part that was checked, and nothing else.
func TestE2E_PluginWebPartIsTheOneThatWasChecked(t *testing.T) {
	const name, unverified = "com.paca.web-good", "com.paca.web-changed"
	app := preparePluginApp(t, map[string]string{"DB_APP_ROLE": scopeAppRole})
	entry := func(plugin string) string { return filepath.Join(app.frontendDir, plugin, "assets/remoteEntry.js") }
	for _, plugin := range []string{name, unverified} {
		app.placeFull(plugin)
		app.register(plugin, fullManifest(plugin), app.hashes(plugin))
	}
	flipByte(t, entry(unverified))
	app.start()

	expect := func(t *testing.T, path string, status int, body string) webAnswer {
		t.Helper()
		got := app.web(http.MethodGet, path, nil)
		if got.status != status || (status == http.StatusOK && got.body != body) {
			t.Errorf("%s: %d %q, want %d %q", path, got.status, got.body, status, body)
		}
		return got
	}

	t.Run("the installed file, without signing in", func(t *testing.T) {
		got := expect(t, name+"/assets/remoteEntry.js", http.StatusOK, "export {}")
		if kind := got.header.Get("Content-Type"); !strings.HasPrefix(kind, "text/javascript") {
			t.Errorf("content type %q", kind)
		}
		tag := got.header.Get("ETag")
		if want := `"` + app.hashes(name)["frontend/assets/remoteEntry.js"] + `"`; tag != want {
			t.Errorf("ETag %s, want %s", tag, want)
		}
		if again := app.web(http.MethodGet, name+"/assets/remoteEntry.js", map[string]string{"If-None-Match": tag}); again.status != http.StatusNotModified {
			t.Errorf("asked again: %d", again.status)
		}
	})

	t.Run("later changes on the server do not reach the browser", func(t *testing.T) {
		original := "export {}"
		writeFile(t, entry(name), []byte("changed()"))
		writeFile(t, filepath.Join(app.frontendDir, name, "assets/added.js"), []byte("added()"))
		expect(t, name+"/assets/remoteEntry.js", http.StatusOK, original)
		expect(t, name+"/assets/added.js", http.StatusNotFound, "")
		writeFile(t, entry(name), []byte(original))
	})

	t.Run("nothing but web files of a plugin that is loaded", func(t *testing.T) {
		for _, path := range []string{
			unverified + "/assets/remoteEntry.js",
			name, name + "/", name + "/assets", name + "/backend.wasm", name + "/mcp.js",
			name + "/..%2f" + unverified + "/assets/remoteEntry.js",
			"com.paca.unknown/assets/remoteEntry.js",
		} {
			expect(t, path, http.StatusNotFound, "")
		}
		if got := app.web(http.MethodPost, name+"/assets/remoteEntry.js", nil); got.status != http.StatusMethodNotAllowed {
			t.Errorf("POST: %d", got.status)
		}
	})

	// From here on with a plugin installed into the running application.
	const installed = "com.paca.web-installed"
	app.placeFull(installed)
	status, body := app.call(http.MethodPost, "/admin/plugins", map[string]any{
		"name": installed, "version": "1.0.0", "enabled": true, "manifest": fullManifest(installed), "files_sha256": app.hashes(installed),
	})
	if status != http.StatusCreated {
		t.Fatalf("install: %d %s", status, body)
	}
	change := func(t *testing.T, want int, fields map[string]any) {
		t.Helper()
		path := "/admin/plugins/" + app.listed(app.token)[installed].ID
		if status, body := app.call(http.MethodPatch, path, fields); status != want {
			t.Fatalf("change %v: %d %s, want %d", fields, status, body, want)
		}
	}
	const file = installed + "/assets/remoteEntry.js"

	t.Run("the new files once a new version is installed", func(t *testing.T) {
		before := expect(t, file, http.StatusOK, "export {}").header.Get("ETag")
		writeFile(t, entry(installed), []byte("second()"))
		expect(t, file, http.StatusOK, "export {}")
		change(t, http.StatusOK, map[string]any{"version": "2.0.0", "files_sha256": app.hashes(installed)})
		if after := expect(t, file, http.StatusOK, "second()").header.Get("ETag"); after == before {
			t.Error("same ETag for other bytes")
		}
	})

	t.Run("the running version's files after a version that does not start", func(t *testing.T) {
		module := filepath.Join(app.wasmDir, installed, "backend.wasm")
		working, err := os.ReadFile(module)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, module, []byte("not a module"))
		writeFile(t, entry(installed), []byte("third()"))
		change(t, http.StatusInternalServerError, map[string]any{"version": "3.0.0", "files_sha256": app.hashes(installed)})
		if status, body := app.call(http.MethodGet, "/plugins/"+installed+"/hello", nil); status != http.StatusOK {
			t.Errorf("the running version: %d %s", status, body)
		}
		expect(t, file, http.StatusOK, "second()")
		if got := app.listed(app.token)[installed]; !got.Enabled || got.LoadError != "" || got.MCPSHA256 == "" {
			t.Errorf("the running version is listed as %+v", got)
		}
		writeFile(t, module, working)
		writeFile(t, entry(installed), []byte("second()"))
	})

	t.Run("nothing while it is turned off", func(t *testing.T) {
		change(t, http.StatusOK, map[string]any{"enabled": false})
		expect(t, file, http.StatusNotFound, "")
		change(t, http.StatusOK, map[string]any{"enabled": true})
		expect(t, file, http.StatusOK, "second()")
	})
}
