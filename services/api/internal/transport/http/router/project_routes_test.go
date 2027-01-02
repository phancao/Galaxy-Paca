package router

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	projectobjectdom "github.com/Paca-AI/api/internal/domain/projectobject"
	"github.com/Paca-AI/api/internal/platform/wiki"
	"github.com/Paca-AI/api/internal/transport/http/handler"
	httpmw "github.com/Paca-AI/api/internal/transport/http/middleware"

	wikispacesvc "github.com/Paca-AI/api/internal/service/wikispace"
)

const projectObjectsDoc = "../../../../../../docs/api/project-object-checks.md"

// allHandlers registers every optional surface, so that the walk sees every
// route the service can serve.
func allHandlers() Deps {
	return Deps{
		Health:       &handler.HealthHandler{},
		Auth:         &handler.AuthHandler{},
		User:         &handler.UserHandler{},
		GlobalRole:   &handler.GlobalRoleHandler{},
		Project:      &handler.ProjectHandler{},
		Task:         &handler.TaskHandler{},
		Version:      &handler.VersionHandler{},
		Component:    &handler.ComponentHandler{},
		Worklog:      &handler.WorklogHandler{},
		Sprint:       &handler.SprintHandler{},
		View:         &handler.ViewHandler{},
		Attachment:   &handler.AttachmentHandler{},
		Notification: &handler.NotificationHandler{},
		APIKey:       &handler.APIKeyHandler{},
		Plugin:       &handler.PluginHandler{},
		Agent:        &handler.AgentHandler{},
		Conversation: &handler.ConversationHandler{},
		Workflow:     &handler.WorkflowHandler{},
		Wiki: handler.NewWikiHandler(wikispacesvc.New(nil,
			wiki.New("http://wiki.invalid", "token", ""), nil, nil, nil, "", nil)),
	}
}

// TestProjectObjectsDoc keeps the published table of routes and checks equal
// to the running router. Regenerate it with UPDATE_DOCS=1.
func TestProjectObjectsDoc(t *testing.T) {
	var routes []string
	err := chi.Walk(New(allHandlers()).(chi.Routes), func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		_, route, found := strings.Cut(pattern, "/projects/{projectId}")
		if !found {
			return nil
		}
		checks, err := httpmw.DescribeRoute("/projects/{projectId}" + route)
		if err != nil {
			return err
		}
		if len(checks) == 0 {
			checks = []string{"—"}
		}
		name := strings.TrimSuffix(route, "/")
		if name == "" {
			name = "(the project itself)"
		}
		body := "—"
		if method != http.MethodGet && method != http.MethodDelete {
			body = "yes"
		}
		routes = append(routes, fmt.Sprintf("| `%s` | `%s` | %s | %s |", name, method, strings.Join(checks, "<br>"), body))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) < 100 {
		t.Fatalf("expected every project route, got %d", len(routes))
	}
	sort.Strings(routes)

	var doc strings.Builder
	doc.WriteString(`# Project object checks

Generated from the router by ` + "`TestProjectObjectsDoc`" + `; do not edit by hand.
Regenerate with ` + "`UPDATE_DOCS=1 go test ./internal/transport/http/router -run TestProjectObjectsDoc`" + `.

Rules (ADR-039 A2), applied in one place, ` + "`middleware/project_objects.go`" + `, to
every route under ` + "`/api/v1/projects/{projectId}`" + `:

1. Every object named in the path, the query or the JSON body must belong to the
   project in the path.
2. A child object must belong to exactly the parent in the path.
3. An object that does not is answered like one that does not exist.
4. The permission check runs first, so a caller without access to the project
   gets the usual 403.
5. Copying configuration needs read permission on the source project, which
   must be in the same workspace.
6. A chat session with an agent, and every conversation in it, belongs to the
   member who started it. For anyone else, administrators and agents included,
   it does not exist, and lists leave it out.

A route with a parameter nobody wrote a rule for stops the service at startup.

## Fields checked in the body of every write

| Field | Must be |
|---|---|
`)
	for _, field := range httpmw.DescribeBodyFields() {
		name, rule, _ := strings.Cut(field, ": ")
		fmt.Fprintf(&doc, "| `%s` | %s |\n", name, rule)
	}
	fmt.Fprintf(&doc, "\n## Routes (%d)\n\n| Route | Method | Checked in path and query | Body fields checked |\n|---|---|---|---|\n%s\n",
		len(routes), strings.Join(routes, "\n"))

	if os.Getenv("UPDATE_DOCS") != "" {
		if err := os.WriteFile(projectObjectsDoc, []byte(doc.String()), 0o644); err != nil { //nolint:gosec // public documentation
			t.Fatal(err)
		}
	}
	published, err := os.ReadFile(projectObjectsDoc)
	if err != nil {
		t.Fatal(err)
	}
	if string(published) != doc.String() {
		t.Error("docs/api/project-object-checks.md is out of date: run with UPDATE_DOCS=1")
	}
}

type noObjects struct{}

func (noObjects) AllBelong(context.Context, projectobjectdom.Query) (bool, error) { return false, nil }

// Every way of registering a route on a guarded router is guarded.
func TestProjectRouter_GuardsEveryRegistration(t *testing.T) {
	served := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	register := map[string]func(r chi.Router){
		"Get":        func(r chi.Router) { r.Get("/tasks/{taskId}", served) },
		"Method":     func(r chi.Router) { r.Method(http.MethodGet, "/tasks/{taskId}", http.HandlerFunc(served)) },
		"MethodFunc": func(r chi.Router) { r.MethodFunc(http.MethodGet, "/tasks/{taskId}", served) },
		"Handle":     func(r chi.Router) { r.Handle("/tasks/{taskId}", http.HandlerFunc(served)) },
		"HandleFunc": func(r chi.Router) { r.HandleFunc("/tasks/{taskId}", served) },
		"With":       func(r chi.Router) { r.With().Get("/tasks/{taskId}", served) },
		"Group":      func(r chi.Router) { r.Group(func(r chi.Router) { r.Get("/tasks/{taskId}", served) }) },
		"Route": func(r chi.Router) {
			r.Route("/tasks", func(r chi.Router) {
				r.Route("/{taskId}", func(r chi.Router) { r.With().Get("/", served) })
			})
		},
	}
	for name, add := range register {
		t.Run(name, func(t *testing.T) {
			mux := chi.NewRouter()
			mux.Route("/projects/{projectId}", func(r chi.Router) {
				add(guardProjectObjects(r, "/projects/{projectId}", httpmw.NewProjectObjectGuard(noObjects{}, nil)))
			})
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/projects/"+uuid.NewString()+"/tasks/"+uuid.NewString(), nil))
			if w.Code != http.StatusNotFound || w.Body.Len() == 0 {
				t.Errorf("expected the guard's 404, got %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestProjectRouter_StopsAtStartup(t *testing.T) {
	for name, add := range map[string]func(r chi.Router){
		"parameter without a rule": func(r chi.Router) { r.Get("/things/{thingId}", func(http.ResponseWriter, *http.Request) {}) },
		"mounted router":           func(r chi.Router) { r.Mount("/things", chi.NewRouter()) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("expected a panic")
				}
			}()
			add(guardProjectObjects(chi.NewRouter(), "/projects/{projectId}", httpmw.NewProjectObjectGuard(noObjects{}, nil)))
		})
	}
}
