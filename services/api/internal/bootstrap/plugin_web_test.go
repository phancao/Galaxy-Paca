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

// A session gets its own tenant's files and no other's. Without a session a
// file is given only when every tenant that has it has the same one.
func TestPluginFilesBelongToTheTenantOfTheSession(t *testing.T) {
	tokens := jwttoken.New("plugin-web-test-secret-of-32-bytes!", time.Hour, time.Hour)
	first := &tenantApp{code: "first", plugins: webPart{"p/differs.js": "first", "p/same.js": "same", "p/one.js": "only first"}}
	second := &tenantApp{code: "second", plugins: webPart{"p/differs.js": "second", "p/same.js": "same"}}
	// Turned off, or not passing the check: the runtime has no files of it.
	off := &tenantApp{code: "off", plugins: webPart{}}
	m := newTenantMux(first, map[string]*tenantApp{"first": first, "second": second, "off": off, "none": {code: "none"}},
		tenantResolver{session: tokens}, slog.Default())
	session := func(tenant string) string {
		token, err := tokens.ForTenant(tenant).IssueAccess(uuid.NewString(), "someone", "USER", uuid.NewString(), false)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	forged, err := jwttoken.New("another-secret-of-at-least-32-bytes!", time.Hour, time.Hour).
		ForTenant("second").IssueAccess(uuid.NewString(), "someone", "USER", uuid.NewString(), false)
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name, file, cookie, bearer, apiKey, want string // want "": 404
	}{
		{name: "own version, first", file: "differs.js", cookie: session("first"), want: "first"},
		{name: "own version, second", file: "differs.js", cookie: session("second"), want: "second"},
		{name: "own version by bearer", file: "differs.js", bearer: session("second"), want: "second"},
		{name: "off here, different elsewhere", file: "differs.js", cookie: session("off")},
		{name: "off here, same elsewhere", file: "same.js", cookie: session("off")},
		{name: "no plugins here", file: "same.js", cookie: session("none")},
		{name: "file only another tenant has", file: "one.js", cookie: session("second")},
		{name: "tenant that is not served", file: "same.js", cookie: session("elsewhere")},
		{name: "session without a tenant", file: "same.js", cookie: session("")},
		{name: "two tenants at once", file: "same.js", cookie: session("first"), bearer: session("second")},
		{name: "no session, same everywhere", file: "same.js", want: "same"},
		{name: "no session, one tenant has it", file: "one.js", want: "only first"},
		{name: "no session, different", file: "differs.js"},
		{name: "no session, nobody has it", file: "unknown.js"},
		{name: "not a token, same", file: "same.js", cookie: "not a token", want: "same"},
		{name: "not a token, different", file: "differs.js", cookie: "not a token"},
		{name: "forged token, different", file: "differs.js", cookie: forged},
		{name: "unproven API key, different", file: "differs.js", apiKey: "paca_second_made-up"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/plugins/p/"+c.file, nil)
			if c.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "access_token", Value: c.cookie})
			}
			if c.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+c.bearer)
			}
			if c.apiKey != "" {
				req.Header.Set("X-API-Key", c.apiKey)
			}
			rec := httptest.NewRecorder()
			m.ServeHTTP(rec, req)
			if c.want == "" {
				if rec.Code != http.StatusNotFound {
					t.Errorf("%d %q, want 404", rec.Code, rec.Body)
				}
				return
			}
			if rec.Code != http.StatusOK || rec.Body.String() != c.want {
				t.Errorf("%d %q, want %q", rec.Code, rec.Body, c.want)
			}
		})
	}
}
