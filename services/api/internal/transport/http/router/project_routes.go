package router

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	httpmw "github.com/Paca-AI/api/internal/transport/http/middleware"
)

// projectRouter is a chi.Router that puts the project object guard in front of
// every handler registered through it (ADR-039 A2). Wrapping the router rather
// than each route means a new route is guarded without anyone remembering to,
// and a route with a parameter nobody wrote a rule for fails at startup.
//
// chi knows all URL parameters only once the final route has matched, so the
// guard wraps the handler itself. That also puts it after the permission
// middleware given to With.
type projectRouter struct {
	chi.Router
	prefix string
	guard  *httpmw.ProjectObjectGuard
}

// guardProjectObjects wraps r, which serves the routes under prefix.
func guardProjectObjects(r chi.Router, prefix string, guard *httpmw.ProjectObjectGuard) chi.Router {
	return &projectRouter{Router: r, prefix: prefix, guard: guard}
}

func (p *projectRouter) wrap(r chi.Router, prefix string) chi.Router {
	return &projectRouter{Router: r, prefix: prefix, guard: p.guard}
}

func (p *projectRouter) guarded(pattern string, h http.Handler) http.Handler {
	check, err := p.guard.ForRoute(p.prefix + pattern)
	if err != nil {
		panic("router: " + err.Error())
	}
	return check(h)
}

func (p *projectRouter) With(middlewares ...func(http.Handler) http.Handler) chi.Router {
	return p.wrap(p.Router.With(middlewares...), p.prefix)
}

func (p *projectRouter) Group(fn func(r chi.Router)) chi.Router {
	return p.wrap(p.Router.Group(func(r chi.Router) { fn(p.wrap(r, p.prefix)) }), p.prefix)
}

func (p *projectRouter) Route(pattern string, fn func(r chi.Router)) chi.Router {
	prefix := p.prefix + pattern
	return p.wrap(p.Router.Route(pattern, func(r chi.Router) { fn(p.wrap(r, prefix)) }), prefix)
}

// Mount would hide the mounted routes' parameters from the guard.
func (p *projectRouter) Mount(pattern string, _ http.Handler) {
	panic("router: " + p.prefix + pattern + ": register project routes directly, not with Mount")
}

func (p *projectRouter) Handle(pattern string, h http.Handler) {
	p.Router.Handle(pattern, p.guarded(pattern, h))
}

func (p *projectRouter) HandleFunc(pattern string, h http.HandlerFunc) { p.Handle(pattern, h) }

func (p *projectRouter) Method(method, pattern string, h http.Handler) {
	p.Router.Method(method, pattern, p.guarded(pattern, h))
}

func (p *projectRouter) MethodFunc(method, pattern string, h http.HandlerFunc) {
	p.Method(method, pattern, h)
}

func (p *projectRouter) Connect(pattern string, h http.HandlerFunc) {
	p.Method(http.MethodConnect, pattern, h)
}

func (p *projectRouter) Delete(pattern string, h http.HandlerFunc) {
	p.Method(http.MethodDelete, pattern, h)
}

func (p *projectRouter) Get(pattern string, h http.HandlerFunc) {
	p.Method(http.MethodGet, pattern, h)
}

func (p *projectRouter) Head(pattern string, h http.HandlerFunc) {
	p.Method(http.MethodHead, pattern, h)
}

func (p *projectRouter) Options(pattern string, h http.HandlerFunc) {
	p.Method(http.MethodOptions, pattern, h)
}

func (p *projectRouter) Patch(pattern string, h http.HandlerFunc) {
	p.Method(http.MethodPatch, pattern, h)
}

func (p *projectRouter) Post(pattern string, h http.HandlerFunc) {
	p.Method(http.MethodPost, pattern, h)
}

func (p *projectRouter) Put(pattern string, h http.HandlerFunc) {
	p.Method(http.MethodPut, pattern, h)
}

func (p *projectRouter) Trace(pattern string, h http.HandlerFunc) {
	p.Method(http.MethodTrace, pattern, h)
}
