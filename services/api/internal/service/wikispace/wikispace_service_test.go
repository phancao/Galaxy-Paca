package wikispace_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	projectdom "github.com/Paca-AI/api/internal/domain/project"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	wikispacedom "github.com/Paca-AI/api/internal/domain/wikispace"
	"github.com/Paca-AI/api/internal/platform/wiki"
	wikispacesvc "github.com/Paca-AI/api/internal/service/wikispace"
)

// Every call to the Wiki runs as the person who asked. These tests hold that a
// caller the Wiki cannot be told about is refused before any request is sent.

const (
	folderID   = "folder-1"
	pageID     = "page-1"
	tenantCode = "tenant-1"
)

type wikiRequest struct {
	method, actAs, actAsEmail, actAsTenant string
}

// recordingWiki answers every RPC method and keeps what it was asked. Like the
// Wiki (ADR-058), it refuses to act as a person whose tenant is not named.
type recordingWiki struct {
	mu       sync.Mutex
	requests []wikiRequest
}

func (w *recordingWiki) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	w.mu.Lock()
	w.requests = append(w.requests, wikiRequest{
		method:      method,
		actAs:       r.Header.Get("X-Galaxy-Act-As"),
		actAsEmail:  r.Header.Get("X-Galaxy-Act-As-Email"),
		actAsTenant: r.Header.Get("X-Galaxy-Act-As-Tenant"),
	})
	w.mu.Unlock()
	rw.Header().Set("Content-Type", "application/json")
	if r.Header.Get("X-Galaxy-Act-As") != "" && r.Header.Get("X-Galaxy-Act-As-Tenant") == "" {
		rw.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(rw).Encode(map[string]any{"ok": false, "status": 401, "error": "authentication_required",
			"message": "TENANT_REQUIRED: act-as needs x-galaxy-act-as-tenant"})
		return
	}

	var data any
	switch method {
	case "folders.records":
		data = []any{map[string]any{"id": pageID, "title": "page", "url": "/doc/page"}}
	case "records.search":
		data = []any{}
	case "folders.create", "folders.info", "folders.update":
		data = map[string]any{"id": folderID, "url": "/space", "permission": "read"}
	default:
		data = map[string]any{"id": pageID, "title": "page", "url": "/doc/page"}
	}
	_ = json.NewEncoder(rw).Encode(map[string]any{"ok": true, "status": 200, "data": data})
}

func (w *recordingWiki) received() []wikiRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]wikiRequest(nil), w.requests...)
}

// fakeSpaces is the Paca side of the Wiki association. Writes are counted so a
// refused call can be shown to leave nothing behind.
type fakeSpaces struct {
	wikispacedom.Repository
	space  *wikispacedom.ProjectWikiSpace
	writes int
}

func (f *fakeSpaces) GetSpace(context.Context, uuid.UUID) (*wikispacedom.ProjectWikiSpace, error) {
	if f.space == nil {
		return nil, wikispacedom.ErrSpaceNotFound
	}
	return f.space, nil
}

func (f *fakeSpaces) SaveSpace(_ context.Context, s *wikispacedom.ProjectWikiSpace) error {
	f.writes++
	f.space = s
	return nil
}

func (f *fakeSpaces) AddTaskLink(context.Context, *wikispacedom.TaskWikiLink) error {
	f.writes++
	return nil
}

// fakeProjects holds one open project: only private ones start the member sync
// in the background.
type fakeProjects struct{ projectdom.Repository }

func (fakeProjects) FindByID(_ context.Context, id uuid.UUID) (*projectdom.Project, error) {
	return &projectdom.Project{ID: id, Name: "project", IsPublic: true}, nil
}

type fakeUsers struct {
	userdom.Repository
	find func() (*userdom.User, error)
}

func (f fakeUsers) FindByID(context.Context, uuid.UUID) (*userdom.User, error) { return f.find() }

// wikiOperation is one service method that calls the Wiki.
type wikiOperation struct {
	name        string
	provisioned bool // the project already has a space
	run         func(s *wikispacesvc.Service, user uuid.UUID) error
}

func wikiOperations() []wikiOperation {
	ctx := context.Background()
	project := uuid.New()
	return []wikiOperation{
		{"EnsureSpace, new space", false, func(s *wikispacesvc.Service, user uuid.UUID) error {
			_, err := s.EnsureSpace(ctx, project, user)
			return err
		}},
		{"EnsureSpace, existing space", true, func(s *wikispacesvc.Service, user uuid.UUID) error {
			_, err := s.EnsureSpace(ctx, project, user)
			return err
		}},
		{"SetSpaceVisibility", true, func(s *wikispacesvc.Service, user uuid.UUID) error {
			_, err := s.SetSpaceVisibility(ctx, project, user, wikispacedom.VisibilityTeamRead)
			return err
		}},
		{"Tree", true, func(s *wikispacesvc.Service, user uuid.UUID) error {
			_, _, err := s.Tree(ctx, project, user)
			return err
		}},
		{"Search", true, func(s *wikispacesvc.Service, user uuid.UUID) error {
			_, err := s.Search(ctx, project, user, "query")
			return err
		}},
		{"CreatePage", true, func(s *wikispacesvc.Service, user uuid.UUID) error {
			_, err := s.CreatePage(ctx, project, user, "title")
			return err
		}},
		{"RenamePage", true, func(s *wikispacesvc.Service, user uuid.UUID) error {
			_, err := s.RenamePage(ctx, project, user, pageID, "title")
			return err
		}},
		{"DeletePage", true, func(s *wikispacesvc.Service, user uuid.UUID) error {
			return s.DeletePage(ctx, project, user, pageID)
		}},
		{"AddTaskLink", true, func(s *wikispacesvc.Service, user uuid.UUID) error {
			_, err := s.AddTaskLink(ctx, uuid.New(), user, pageID)
			return err
		}},
	}
}

// runOperation runs op as user in tenant and returns what the Wiki received,
// how many rows Paca wrote and the error of the operation.
func runOperation(t *testing.T, op wikiOperation, tenant string, user uuid.UUID, find func() (*userdom.User, error)) ([]wikiRequest, int, error) {
	t.Helper()
	recorder := &recordingWiki{}
	srv := httptest.NewServer(recorder)
	defer srv.Close()
	spaces := &fakeSpaces{}
	if op.provisioned {
		spaces.space = &wikispacedom.ProjectWikiSpace{WikiFolderID: folderID, WikiURL: "/space"}
	}
	svc := wikispacesvc.New(spaces, wiki.New(srv.URL, "service-token", ""),
		fakeProjects{}, nil, fakeUsers{find: find}, tenant, nil)
	err := op.run(svc, user)
	return recorder.received(), spaces.writes, err
}

func TestUnidentifiedCallerNeverReachesTheWiki(t *testing.T) {
	errDatabase := errors.New("database is down")
	found := func(u userdom.User) func() (*userdom.User, error) {
		return func() (*userdom.User, error) { return &u, nil }
	}
	failed := func(err error) func() (*userdom.User, error) {
		return func() (*userdom.User, error) { return nil, err }
	}
	callers := []struct {
		name   string
		tenant string
		user   uuid.UUID
		find   func() (*userdom.User, error)
		want   error
	}{
		{"nobody signed in", tenantCode, uuid.Nil, found(userdom.User{OIDCSub: "not-asked-for"}), wikispacedom.ErrActorUnidentified},
		{"unknown user", tenantCode, uuid.New(), failed(userdom.ErrNotFound), wikispacedom.ErrActorUnidentified},
		{"lookup answers nothing", tenantCode, uuid.New(), failed(nil), wikispacedom.ErrActorUnidentified},
		{"lookup fails", tenantCode, uuid.New(), failed(errDatabase), errDatabase},
		{"no Identity id and no email", tenantCode, uuid.New(), found(userdom.User{Username: "local"}), wikispacedom.ErrActorUnidentified},
		{"blank Identity id", tenantCode, uuid.New(), found(userdom.User{OIDCSub: "  "}), wikispacedom.ErrActorUnidentified},
		// The Wiki ignores the email header when no Identity id comes with it.
		{"email only", tenantCode, uuid.New(), found(userdom.User{Email: "local@example.test"}), wikispacedom.ErrActorUnidentified},
		{"deployment without a tenant", "", uuid.New(), found(userdom.User{OIDCSub: "sub-1"}), wikispacedom.ErrActorUnidentified},
	}
	for _, op := range wikiOperations() {
		for _, caller := range callers {
			t.Run(op.name+"/"+caller.name, func(t *testing.T) {
				requests, writes, err := runOperation(t, op, caller.tenant, caller.user, caller.find)
				if !errors.Is(err, caller.want) {
					t.Errorf("expected error %v, got %v", caller.want, err)
				}
				if len(requests) != 0 {
					t.Errorf("the Wiki was called: %+v", requests)
				}
				if writes != 0 {
					t.Errorf("a refused call wrote %d rows", writes)
				}
			})
		}
	}
}

func TestIdentifiedCallerIsNamedOnEveryWikiCall(t *testing.T) {
	people := map[string]userdom.User{
		"Identity id and email": {OIDCSub: "sub-1", Email: "person@example.test"},
		"Identity id only":      {OIDCSub: "sub-1"},
	}
	for _, op := range wikiOperations() {
		for name, person := range people {
			t.Run(op.name+"/"+name, func(t *testing.T) {
				requests, _, err := runOperation(t, op, tenantCode, uuid.New(), func() (*userdom.User, error) { return &person, nil })
				if err != nil {
					t.Fatalf("expected success, got %v", err)
				}
				if len(requests) == 0 {
					t.Fatal("expected the Wiki to be called")
				}
				for _, req := range requests {
					if req.actAs != person.OIDCSub || req.actAsEmail != person.Email || req.actAsTenant != tenantCode {
						t.Errorf("%s ran as %q %q in tenant %q", req.method, req.actAs, req.actAsEmail, req.actAsTenant)
					}
				}
			})
		}
	}
}
