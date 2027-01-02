package e2e_test

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	jwttoken "github.com/Paca-AI/api/internal/platform/token"
)

// SPA-19043: the host configuration a plugin gets is for administrators to see,
// and a secret is never returned, only whether it is set.

// member registers a person without any administration right and returns their
// access token.
func (a *pluginApp) member(username string) string {
	a.t.Helper()
	id := a.strings1(`
		INSERT INTO users (id, username, password_hash, full_name, role_id)
		SELECT gen_random_uuid(), $1, 'x', $1, id FROM global_roles WHERE name = 'USER'
		RETURNING id::text`, username)[0]
	token, err := jwttoken.New(e2eJWTSecret, e2eAccessTTL, e2eRefreshTTL).IssueAccess(id, username, "USER", "fam-"+username, false)
	if err != nil {
		a.t.Fatal(err)
	}
	return token
}

// manifestsSeenBy returns the manifests of the plugin list by plugin name.
func (a *pluginApp) manifestsSeenBy(token string) map[string]map[string]any {
	a.t.Helper()
	status, body := a.callAs(token, http.MethodGet, "/plugins", nil)
	var list struct {
		Data struct {
			Plugins []struct {
				Name     string         `json:"name"`
				Manifest map[string]any `json:"manifest"`
			} `json:"plugins"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil || status != http.StatusOK {
		a.t.Fatalf("list plugins: %d %s (%v)", status, body, err)
	}
	out := map[string]map[string]any{}
	for _, p := range list.Data.Plugins {
		out[p.Name] = p.Manifest
	}
	return out
}

func TestE2E_PluginConfigIsForAdministrators(t *testing.T) {
	const (
		reader    = "com.paca.config-reader"
		asker     = "com.paca.config-asker"
		secret    = "6c0d1f6a6c0d1f6a6c0d1f6a6c0d1f6a6c0d1f6a6c0d1f6a6c0d1f6a6c0d1f6a"
		publicURL = "https://paca.example.test"
	)
	app := preparePluginApp(t,
		map[string]string{"ENCRYPTION_KEY": secret, "PUBLIC_URL": publicURL, "DB_APP_ROLE": scopeAppRole})
	for name, keys := range map[string][]string{
		reader: {"PUBLIC_URL"}, asker: {"PUBLIC_URL", "ENCRYPTION_KEY", "NO_SUCH_KEY"},
	} {
		manifest := scopeManifest(name)
		manifest["backend"].(map[string]any)["allowedConfigKeys"] = keys
		manifest["frontend"] = map[string]any{"remoteEntryUrl": "/plugins/" + name + "/remoteEntry.js"}
		app.placeWith(name, manifest, map[string]string{"000001.sql": notesMigration})
		writeFile(t, filepath.Join(app.frontendDir, name, "remoteEntry.js"), []byte("export {}"))
		app.register(name, manifest, app.hashes(name))
	}
	app.start()
	idOf := func(name string) string { return app.strings1(`SELECT id::text FROM plugins WHERE name = $1`, name)[0] }
	member := app.member("config-member")

	t.Run("a plugin gets the keys open to plugins and no others", func(t *testing.T) {
		if got := app.ask(reader, "config/get", map[string]any{"key": "PUBLIC_URL"}); got.Value != publicURL {
			t.Errorf("PUBLIC_URL: %+v", got)
		}
		for _, key := range []string{"ENCRYPTION_KEY", "NO_SUCH_KEY"} {
			if got := app.ask(reader, "config/get", map[string]any{"key": key}); got.OK || got.Value != "" {
				t.Errorf("%s was returned", key)
			}
		}
	})

	t.Run("a plugin does not get the caller's credentials", func(t *testing.T) {
		const mark = "not-for-plugins"
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
			app.base+"/api/v1/plugins/"+reader+"/request?page=2&access_token="+mark+"&API-Key="+mark, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Authorization", "X-API-Key", "X-Agent-ID", "X-Internal-Key", "X-Anything"} {
			req.Header.Set(name, mark)
		}
		req.Header.Set("Cookie", "access_token="+mark)
		req.Header.Set("Accept-Language", "vi")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%d %s (%v)", resp.StatusCode, body, err)
		}
		if resp.Header.Get("X-Fixture") != "1" || resp.Header.Get("Set-Cookie") != "" {
			t.Errorf("headers of the plugin's answer: %v", resp.Header)
		}
		if strings.Contains(string(body), mark) {
			t.Errorf("the plugin got a credential: %s", body)
		}
		var got struct{ Headers, Query map[string]string }
		if err := json.Unmarshal(body, &got); err != nil || got.Headers["Accept-Language"] != "vi" || got.Query["page"] != "2" {
			t.Errorf("the plugin did not get the rest of the request: %s (%v)", body, err)
		}
	})

	t.Run("a manifest asking for another key is refused", func(t *testing.T) {
		if status, _ := app.call(http.MethodGet, "/plugins/"+asker+"/hello", nil); status == http.StatusOK {
			t.Error("a plugin registered earlier with such a manifest runs")
		}
		for _, key := range []string{"ENCRYPTION_KEY", "NO_SUCH_KEY"} {
			const name = "com.paca.config-new"
			app.place(name, nil)
			manifest := scopeManifest(name)
			manifest["backend"].(map[string]any)["allowedConfigKeys"] = []string{key}
			status, body := app.call(http.MethodPost, "/admin/plugins", map[string]any{
				"name": name, "version": "1.0.0", "enabled": true, "manifest": manifest,
			})
			if status != http.StatusBadRequest {
				t.Errorf("install asking for %s: %d %s", key, status, body)
			}
			status, body = app.call(http.MethodPatch, "/admin/plugins/"+idOf(reader), map[string]any{"manifest": manifest})
			if status != http.StatusBadRequest {
				t.Errorf("change to a manifest asking for %s: %d %s", key, status, body)
			}
		}
	})

	t.Run("an administrator sees which keys are set and no secret", func(t *testing.T) {
		status, body := app.call(http.MethodGet, "/admin/plugins/"+idOf(asker)+"/config", nil)
		if strings.Contains(string(body), secret) {
			t.Fatal("the answer holds the secret")
		}
		var config struct {
			Data struct {
				Keys []struct {
					Key                   string
					Readable, Secret, Set bool
					Value                 *string
				}
			}
		}
		if err := json.Unmarshal(body, &config); err != nil || status != http.StatusOK || len(config.Data.Keys) != 3 {
			t.Fatalf("%d %s (%v)", status, body, err)
		}
		open, hidden, unknown := config.Data.Keys[0], config.Data.Keys[1], config.Data.Keys[2]
		if !open.Readable || open.Secret || !open.Set || open.Value == nil || *open.Value != publicURL {
			t.Errorf("open key: %s", body)
		}
		if hidden.Readable || !hidden.Secret || !hidden.Set || hidden.Value != nil {
			t.Errorf("secret key: %s", body)
		}
		if unknown.Readable || unknown.Secret || unknown.Set || unknown.Value != nil {
			t.Errorf("unknown key: %s", body)
		}
	})

	t.Run("others neither read nor change it", func(t *testing.T) {
		for _, c := range []struct {
			who, token string
			want       int
		}{{"member", member, http.StatusForbidden}, {"nobody", "", http.StatusUnauthorized}} {
			if status, body := app.callAs(c.token, http.MethodGet, "/admin/plugins/"+idOf(reader)+"/config", nil); status != c.want {
				t.Errorf("%s reads the config: %d %s", c.who, status, body)
			}
			change := map[string]any{"plugin_id": idOf(reader), "extension_point": "view", "settings": map[string]any{"hidden": true}}
			if status, body := app.callAs(c.token, http.MethodPatch, "/admin/plugin-extension-settings", change); status != c.want {
				t.Errorf("%s changes a setting: %d %s", c.who, status, body)
			}
			manifest := app.manifestsSeenBy(c.token)[reader]
			if manifest["frontend"] == nil || manifest["id"] != reader {
				t.Errorf("%s does not get what the web app needs: %v", c.who, manifest)
			}
			for _, part := range []string{"backend", "permissions"} {
				if _, there := manifest[part]; there {
					t.Errorf("%s sees %q of the manifest", c.who, part)
				}
			}
		}
		if app.manifestsSeenBy(app.token)[reader]["backend"] == nil {
			t.Error("an administrator does not see the backend part")
		}
	})
}
