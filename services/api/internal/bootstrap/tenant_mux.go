package bootstrap

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Paca-AI/api/internal/apierr"
	"github.com/Paca-AI/api/internal/platform/database"
	"github.com/Paca-AI/api/internal/transport/http/presenter"
)

// tenantMux sends each request to the dependency graph of the tenant it
// belongs to.
//
// The tenant comes from the credential the request authenticates with, after
// its signature has been checked (tenantResolver). Whichever graph the request
// lands in then authenticates it again from scratch and refuses any credential
// of another tenant, so the two checks do not lean on each other.
//
// A request that cannot be placed is answered here, with a code that says why:
// credentials of two tenants, a verified token naming no tenant, or a tenant
// this deployment does not serve. None of them falls back to the primary.
type tenantMux struct {
	primary *tenantApp
	byCode  map[string]*tenantApp
	tenants tenantResolver
	log     *slog.Logger
	// internal serves the platform bootstrap route. It is the one handler that
	// may act on a tenant the request was not routed to, because it names its
	// tenant in the body and proves itself with the platform service secret
	// instead of a tenant session — see tenant_admin.go for why that door has
	// to exist at all.
	internal *tenantAdminHandler
	// internalUsers is the same door's user plane — list/create/update/
	// soft-delete inside a NAMED tenant, so keeping a tenant's people in step
	// with Vortex no longer needs a long-lived admin key per tenant.
	internalUsers *tenantUsersHandler
}

func newTenantMux(primary *tenantApp, byCode map[string]*tenantApp, tenants tenantResolver, log *slog.Logger) *tenantMux {
	return &tenantMux{primary: primary, byCode: byCode, tenants: tenants, log: log}
}

func (m *tenantMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// /internal/* is deliberately outside every tenant graph: it carries no
	// tenant credential, so picking a tenant for it would pick the wrong one.
	// It is not under /api/, so the public gateway never forwards it.
	if strings.HasPrefix(r.URL.Path, "/internal/") {
		if r.URL.Path == "/internal/tenant-admin" && m.internal != nil {
			m.internal.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/internal/tenant-users" && m.internalUsers != nil {
			m.internalUsers.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, pluginWebPath) {
		m.servePluginFile(w, r)
		return
	}
	app, runAs, err := m.pick(r)
	if err != nil {
		var apiErr *apierr.Error
		if errors.As(err, &apiErr) {
			m.log.Warn("tenant refused", "code", apiErr.Code, "method", r.Method, "path", r.URL.Path)
		}
		presenter.Error(w, r, err)
		return
	}
	app.handler.ServeHTTP(w, r.WithContext(database.WithTenant(r.Context(), runAs)))
}

// pick returns the tenant graph that serves r and the tenant key every
// statement of r runs as (SPA-14150, ADR-036 T3), or the refusal to answer
// with.
//
// The primary serves what names no tenant at all: the login and other public
// routes, and API keys minted before keys carried a tenant — those exist only
// in the primary's database. It also receives requests whose token did not
// verify, solely so its authentication can refuse them; such a request runs as
// the tenant its token claims, which can only narrow what it reaches.
func (m *tenantMux) pick(r *http.Request) (app *tenantApp, runAs string, err error) {
	res, err := m.tenants.resolve(r)
	if err != nil {
		return nil, "", err
	}
	if !res.decided {
		if res.narrowTo != "" {
			return m.primary, res.narrowTo, nil
		}
		return m.primary, database.TenantKey(m.primary.code), nil
	}
	app, served := m.byCode[res.tenant]
	if served {
		return app, database.TenantKey(app.code), nil
	}
	if res.tenant == "" {
		return nil, "", apierr.New(apierr.CodeTenantRequired,
			"this token names no tenant; sign in again and choose a workspace")
	}
	return nil, "", apierr.New(apierr.CodeTenantNotServed,
		"this deployment does not serve the tenant of this credential")
}
