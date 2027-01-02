package e2e_test

import (
	"context"
	"io"
	"net/http"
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

	t.Run("nothing once it is turned off", func(t *testing.T) {
		path := "/admin/plugins/" + app.listed(app.token)[name].ID
		if status, body := app.call(http.MethodPatch, path, map[string]any{"enabled": false}); status != http.StatusOK {
			t.Fatalf("turn off: %d %s", status, body)
		}
		expect(t, name+"/assets/remoteEntry.js", http.StatusNotFound, "")
	})
}
