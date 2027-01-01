package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// wikiStub answers the few Wiki RPC methods Paca calls. A folder holds one
// page, whose id is the folder id plus "-page".
type wikiStub struct {
	url string

	mu       sync.Mutex
	changed  []string // "method recordID" of every page write it received
	requests int      // every request it received
}

func newWikiStub(t *testing.T) *wikiStub {
	t.Helper()
	stub := &wikiStub{}
	srv := httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(srv.Close)
	stub.url = srv.URL
	return stub
}

func (s *wikiStub) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	s.requests++
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	// The Wiki's own rule (ADR-058): acting as a person needs their tenant.
	if r.Header.Get("X-Galaxy-Act-As") != "" && r.Header.Get("X-Galaxy-Act-As-Tenant") == "" {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "status": 401, "error": "authentication_required",
			"message": "TENANT_REQUIRED: act-as needs x-galaxy-act-as-tenant"})
		return
	}
	page := map[string]any{"id": body.ID, "title": "page", "url": "/doc/" + body.ID}
	var data any
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	switch method {
	case "folders.create":
		data = map[string]any{"id": uuid.NewString(), "name": "space", "url": "/space"}
	case "folders.info", "folders.update":
		data = map[string]any{"id": body.ID, "name": "space", "url": "/space"}
	case "folders.records":
		data = []any{map[string]any{"id": body.ID + "-page", "title": "page", "url": "/doc/page"}}
	case "records.search":
		data = []any{}
	case "records.update", "records.delete":
		s.mu.Lock()
		s.changed = append(s.changed, method+" "+body.ID)
		s.mu.Unlock()
		data = page
	default:
		data = page
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": 200, "data": data})
}

func (s *wikiStub) pageWrites() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.changed...)
}

func (s *wikiStub) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// noMembersCache stands in for the cached project service, which this
// environment does not use.
type noMembersCache struct{}

func (noMembersCache) InvalidateMembersCache(context.Context, uuid.UUID) error { return nil }
