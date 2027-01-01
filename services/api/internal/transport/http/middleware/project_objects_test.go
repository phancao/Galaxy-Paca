package middleware

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	projectobjectdom "github.com/Paca-AI/api/internal/domain/projectobject"
	"github.com/Paca-AI/api/internal/platform/authz"
)

// fakeObjects answers AllBelong from a set of ids and records the questions.
type fakeObjects struct {
	known   map[string]bool
	err     error
	queries []projectobjectdom.Query
}

func (f *fakeObjects) AllBelong(_ context.Context, q projectobjectdom.Query) (bool, error) {
	f.queries = append(f.queries, q)
	for _, id := range q.IDs {
		if !f.known[id] {
			return false, f.err
		}
	}
	return true, f.err
}

// guardedStatus sends one request through the guard of a route and returns the
// status and the body the handler received ("" when it was not reached).
func guardedStatus(t *testing.T, guard *ProjectObjectGuard, method, pattern, path, body string) (status int, handled bool, seen string) {
	t.Helper()
	check, err := guard.ForRoute(pattern)
	if err != nil {
		t.Fatalf("ForRoute(%s): %v", pattern, err)
	}
	r := chi.NewRouter()
	r.With(withClaims("USER")).Method(method, pattern, check(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("handler read body: %v", err)
		}
		handled, seen = true, string(raw)
		w.WriteHeader(http.StatusNoContent)
	})))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body)))
	return w.Code, handled, seen
}

func TestProjectObjectGuard_Body(t *testing.T) {
	project, mine, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	const pattern = "/projects/{projectId}/tasks"
	tests := []struct {
		name, body string
		want       int
	}{
		{"no ids", `{"title":"t"}`, http.StatusNoContent},
		{"own id", `{"sprint_id":"` + mine + `"}`, http.StatusNoContent},
		{"own id in capitals", `{"sprint_id":"` + strings.ToUpper(mine) + `"}`, http.StatusNoContent},
		{"null clears", `{"sprint_id":null}`, http.StatusNoContent},
		{"nil id means not given", `{"sprint_id":"` + uuid.Nil.String() + `"}`, http.StatusNoContent},
		{"unchecked field", `{"note_id":"` + other + `"}`, http.StatusNoContent},
		{"invalid JSON is left to the handler", `{"sprint_id":`, http.StatusNoContent},
		{"empty body is left to the handler", ``, http.StatusNoContent},
		{"foreign id", `{"sprint_id":"` + other + `"}`, http.StatusNotFound},
		{"field in capitals", `{"Sprint_ID":"` + other + `"}`, http.StatusNotFound},
		{"repeated, foreign first", `{"sprint_id":"` + other + `","sprint_id":"` + mine + `"}`, http.StatusNotFound},
		{"repeated, foreign last", `{"sprint_id":"` + mine + `","sprint_id":"` + other + `"}`, http.StatusNotFound},
		{"one of a list", `{"assignee_ids":["` + mine + `","` + other + `"]}`, http.StatusNotFound},
		{"nested in items", `{"items":[{"task_id":"` + mine + `"},{"task_id":"` + other + `"}]}`, http.StatusNotFound},
		{"items in capitals", `{"ITEMS":[{"task_id":"` + other + `"}]}`, http.StatusNotFound},
		{"data after the object", `{"sprint_id":"` + other + `"} trailing`, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			guard := NewProjectObjectGuard(&fakeObjects{known: map[string]bool{mine: true}}, nil)
			status, handled, seen := guardedStatus(t, guard, http.MethodPost, pattern, "/projects/"+project+"/tasks", tt.body)
			if status != tt.want {
				t.Errorf("status = %d, want %d", status, tt.want)
			}
			if handled != (tt.want == http.StatusNoContent) {
				t.Errorf("handler reached = %v", handled)
			}
			if handled && seen != tt.body {
				t.Errorf("handler read %q, want the body unchanged %q", seen, tt.body)
			}
		})
	}
}

func TestProjectObjectGuard_Path(t *testing.T) {
	project, task, comment := uuid.NewString(), uuid.NewString(), uuid.NewString()
	const pattern = "/projects/{projectId}/tasks/{taskId}/comments/{commentId}"
	path := "/projects/" + project + "/tasks/" + task + "/comments/" + comment

	t.Run("asks for the task, then for the comment of that task", func(t *testing.T) {
		objects := &fakeObjects{known: map[string]bool{task: true, comment: true}}
		if status, _, _ := guardedStatus(t, NewProjectObjectGuard(objects, nil), http.MethodGet, pattern, path, ""); status != http.StatusNoContent {
			t.Fatalf("status = %d", status)
		}
		want := []projectobjectdom.Query{
			{Kind: projectobjectdom.KindTask, ProjectID: uuid.MustParse(project), IDs: []string{task}},
			{Kind: projectobjectdom.KindTaskComment, ProjectID: uuid.MustParse(project), ParentID: uuid.MustParse(task), IDs: []string{comment}},
		}
		if !reflect.DeepEqual(objects.queries, want) {
			t.Errorf("queries = %+v, want %+v", objects.queries, want)
		}
	})
	t.Run("malformed id", func(t *testing.T) {
		guard := NewProjectObjectGuard(&fakeObjects{}, nil)
		if status, handled, _ := guardedStatus(t, guard, http.MethodGet, pattern, "/projects/"+project+"/tasks/x/comments/"+comment, ""); status != http.StatusBadRequest || handled {
			t.Errorf("status = %d, handled = %v", status, handled)
		}
	})
	t.Run("a failed lookup refuses", func(t *testing.T) {
		guard := NewProjectObjectGuard(&fakeObjects{err: errors.New("database is down")}, nil)
		if status, handled, _ := guardedStatus(t, guard, http.MethodGet, pattern, path, ""); status != http.StatusInternalServerError || handled {
			t.Errorf("status = %d, handled = %v", status, handled)
		}
	})
	t.Run("no repository refuses", func(t *testing.T) {
		if status, handled, _ := guardedStatus(t, NewProjectObjectGuard(nil, nil), http.MethodGet, pattern, path, ""); status != http.StatusInternalServerError || handled {
			t.Errorf("status = %d, handled = %v", status, handled)
		}
	})
}

func TestProjectObjectGuard_SourceProjectNeedsReadPermission(t *testing.T) {
	project, source := uuid.NewString(), uuid.NewString()
	const pattern = "/projects/{projectId}/copy-config"
	tests := []struct {
		name   string
		exists bool
		perms  []authz.Permission
		want   int
	}{
		{"readable", true, []authz.Permission{authz.PermissionProjectsRead, authz.PermissionTasksRead}, http.StatusNoContent},
		{"only the project, not its tasks", true, []authz.Permission{authz.PermissionProjectsRead}, http.StatusNotFound},
		{"not readable", true, nil, http.StatusNotFound},
		{"missing", false, []authz.Permission{authz.PermissionProjectsRead, authz.PermissionTasksRead}, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			guard := NewProjectObjectGuard(&fakeObjects{known: map[string]bool{source: tt.exists}},
				authz.NewAuthorizer(&mockPermissionStore{projectPerms: tt.perms}))
			status, _, _ := guardedStatus(t, guard, http.MethodPost, pattern, "/projects/"+project+"/copy-config", `{"source_project_id":"`+source+`"}`)
			if status != tt.want {
				t.Errorf("status = %d, want %d", status, tt.want)
			}
		})
	}
}

func TestProjectObjectGuard_RefusesRoutesNobodyDecidedAbout(t *testing.T) {
	guard := NewProjectObjectGuard(&fakeObjects{}, nil)
	for _, pattern := range []string{
		"/projects/{projectId}/things/{thingId}",
		"/projects/{projectId}/comments/{commentId}", // no task in the path
		"/tasks/{taskId}",                            // no project in the path
	} {
		if _, err := guard.ForRoute(pattern); err == nil {
			t.Errorf("ForRoute(%s): expected an error", pattern)
		}
	}
}

func TestRules_HaveAnAnswerForMissingObjects(t *testing.T) {
	rules := map[string]objectRule{"sprint_id (query)": queryRules("/projects/{projectId}/views")["sprint_id"]}
	for name, rule := range pathRules {
		rules[name] = rule
	}
	for name, rule := range bodyRules {
		rules[name] = rule
	}
	for name, rule := range rules {
		if rule.enforcedBy == "" && notFoundErrors[rule.kind] == nil {
			t.Errorf("%s: no not-found answer for %q", name, rule.kind)
		}
	}
}

// requestsOutsideProjects are request types of routes that are not under a
// project, so the guard never sees them.
var requestsOutsideProjects = map[string]bool{
	"ReplaceUserGlobalRolesRequest":       true,
	"UpdatePluginExtensionSettingRequest": true,
}

// TestBodyRules_CoverEveryRequestField reads the request types, so that a new
// id field fails here until somebody decides what it must belong to.
func TestBodyRules_CoverEveryRequestField(t *testing.T) {
	fields, containers := requestFields(t, "../dto")
	if len(fields) < 15 {
		t.Fatalf("expected to find the request types, found only %v", fields)
	}
	for name, where := range fields {
		_, checked := bodyRules[name]
		_, explained := bodyFieldsWithoutRule[name]
		if !checked && !explained {
			t.Errorf("%s in %s: add it to bodyRules, or to bodyFieldsWithoutRule with a reason", name, where)
		}
		if checked && explained {
			t.Errorf("%s is in both maps", name)
		}
	}
	for name, where := range containers {
		if !bodyContainers[name] {
			t.Errorf("%s in %s holds objects with ids: add it to bodyContainers", name, where)
		}
	}
}

// requestFields returns the JSON names of id fields in request types, and of
// the fields that hold lists of objects with id fields.
func requestFields(t *testing.T, dir string) (ids, containers map[string]string) {
	t.Helper()
	type structType struct {
		name string
		body *ast.StructType
	}
	structs := map[string]*ast.StructType{}
	var requests []structType
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatalf("list %s: %v", dir, err)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if spec, ok := n.(*ast.TypeSpec); ok {
				if body, ok := spec.Type.(*ast.StructType); ok {
					structs[spec.Name.Name] = body
					if strings.HasSuffix(spec.Name.Name, "Request") && !requestsOutsideProjects[spec.Name.Name] {
						requests = append(requests, structType{spec.Name.Name, body})
					}
				}
			}
			return true
		})
	}
	sort.Slice(requests, func(i, j int) bool { return requests[i].name < requests[j].name })

	ids, containers = map[string]string{}, map[string]string{}
	var visit func(where string, body *ast.StructType) (found bool)
	visit = func(where string, body *ast.StructType) (found bool) {
		for _, field := range body.Fields.List {
			if field.Tag == nil {
				continue
			}
			name, _, _ := strings.Cut(reflect.StructTag(strings.Trim(field.Tag.Value, "`")).Get("json"), ",")
			if strings.HasSuffix(name, "_id") || strings.HasSuffix(name, "_ids") {
				ids[name], found = where, true
			}
			if list, ok := field.Type.(*ast.ArrayType); ok {
				if item, ok := list.Elt.(*ast.Ident); ok && structs[item.Name] != nil && visit(item.Name, structs[item.Name]) {
					containers[name], found = where, true
				}
			}
		}
		return found
	}
	for _, request := range requests {
		visit(request.name, request.body)
	}
	return ids, containers
}
