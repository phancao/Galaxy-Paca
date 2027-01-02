package bootstrap

import (
	"bytes"
	"net/http"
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
func (m *tenantMux) servePluginFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	name, file, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, pluginWebPath), "/")
	data, sha256, found := m.pluginFile(r, name, file)
	if !found {
		http.NotFound(w, r)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(pluginWebTimeout))
	w.Header().Set("ETag", `"`+sha256+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, file, time.Time{}, bytes.NewReader(data))
}

// pluginFile picks the file r gets. Tenants may run different versions of a
// plugin, or have it turned off:
//
//   - a proven session gets what its own tenant runs, or nothing;
//   - credentials that contradict each other get nothing;
//   - anyone else gets a file only when every tenant that runs it has the same
//     bytes, so the answer never depends on a tenant the request did not prove.
//     The files are open without signing in, as the rest of the web app is, and
//     a page may outlive its session.
func (m *tenantMux) pluginFile(r *http.Request, name, file string) (data []byte, sha256 string, found bool) {
	res, err := m.tenants.resolve(r)
	if err != nil {
		return nil, "", false
	}
	if res.proven {
		app, served := m.byCode[res.tenant]
		if !served || app.plugins == nil {
			return nil, "", false
		}
		return app.plugins.WebFile(name, file)
	}
	for _, app := range m.byCode {
		if app.plugins == nil {
			continue
		}
		theirs, hash, has := app.plugins.WebFile(name, file)
		if !has {
			continue
		}
		if found && hash != sha256 {
			return nil, "", false
		}
		data, sha256, found = theirs, hash, true
	}
	return data, sha256, found
}
