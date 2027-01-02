package bootstrap

import (
	"bytes"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// pluginWebPath is where the web app finds the web parts of plugins:
// /plugins/<plugin id>/<file>. The gateway forwards it here.
const pluginWebPath = "/plugins/"

// pluginWebTimeout is how long sending one file may take. A bundle on a slow
// line needs longer than the server's WriteTimeout allows an API answer.
const pluginWebTimeout = 5 * time.Minute

// pluginWebFiles is the part of the plugin runtime that is needed here.
type pluginWebFiles interface {
	WebFile(pluginName, file string) (data []byte, sha256 string, found bool)
}

// servePluginFile answers with the bytes that were checked when the plugin was
// loaded (SPA-19088); the files on the server are not read again.
//
// The files are program code, the same for everybody and open without signing
// in, as the rest of the web app is. The caller's own tenant comes first, since
// two tenants may have loaded different versions. The others follow because a
// page that is open longer than its session still has parts to load.
func (m *tenantMux) servePluginFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	name, file, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, pluginWebPath), "/")
	apps := make([]*tenantApp, 0, len(m.byCode)+2)
	if app, _, err := m.pick(r); err == nil {
		apps = append(apps, app)
	}
	apps = append(apps, m.primary)
	for _, code := range slices.Sorted(maps.Keys(m.byCode)) {
		apps = append(apps, m.byCode[code])
	}
	for _, app := range apps {
		if app.plugins == nil {
			continue
		}
		data, sha256, found := app.plugins.WebFile(name, file)
		if !found {
			continue
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(pluginWebTimeout))
		w.Header().Set("ETag", `"`+sha256+`"`)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, file, time.Time{}, bytes.NewReader(data))
		return
	}
	http.NotFound(w, r)
}
