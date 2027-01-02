package bootstrap

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	jwttoken "github.com/Paca-AI/api/internal/platform/token"
)

// webPart holds one tenant's files by "<plugin>/<file>".
type webPart map[string]string

func (p webPart) WebFile(plugin, file string) ([]byte, string, bool) {
	text, found := p[plugin+"/"+file]
	return []byte(text), "hash-of-" + text, found
}

// Two tenants may have loaded different versions of a plugin: each gets its
// own, and whoever shows no tenant still gets a part only one of them has.
func TestPluginFilesComeFromTheCallersTenantFirst(t *testing.T) {
	tokens := jwttoken.New("plugin-web-test-secret-of-32-bytes!", time.Hour, time.Hour)
	first := &tenantApp{code: "first", plugins: webPart{"one/a.js": "first"}}
	second := &tenantApp{code: "second", plugins: webPart{"one/a.js": "second", "one/b.js": "only second"}}
	m := newTenantMux(first, map[string]*tenantApp{"first": first, "second": second, "none": {code: "none"}},
		tenantResolver{session: tokens}, slog.Default())
	session, err := tokens.ForTenant("second").IssueAccess(uuid.NewString(), "someone", "USER", uuid.NewString(), false)
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ path, token, want string }{
		{"/plugins/one/a.js", "", "first"},
		{"/plugins/one/a.js", session, "second"},
		{"/plugins/one/b.js", "", "only second"},
		{"/plugins/one/b.js", "not a token", "only second"},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, c.path, nil)
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != c.want {
			t.Errorf("%s with %.10q: %d %q, want %q", c.path, c.token, rec.Code, rec.Body, c.want)
		}
	}
}
