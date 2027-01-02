package nexussync

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
)

// deactivatedStore holds one soft-deleted user linked to "sub-1".
type deactivatedStore struct {
	UserStore
	user     userdom.User
	restored bool
}

func newDeactivatedStore() *deactivatedStore {
	deletedAt := time.Now()
	return &deactivatedStore{user: userdom.User{
		ID: uuid.New(), Username: "alice", OIDCSub: "sub-1",
		DeletedAt: &deletedAt, DeactivationReason: userdom.DeactivatedByIdentity,
	}}
}

func (s *deactivatedStore) FindByOIDCSubIncludingDeleted(context.Context, string) (*userdom.User, error) {
	return &s.user, nil
}

func (s *deactivatedStore) ReopenByIdentity(context.Context, uuid.UUID) (bool, error) {
	s.restored = true
	return true, nil
}

var reactivated = UserChanged{UserID: "sub-1", Status: "active"}

func newTestService(store UserStore) *Service {
	return New(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// SPA-18269: when identity cannot be asked, the event is not settled. It used to
// be answered "no change", so the retry never came and the user stayed out.
func TestRestore_IdentityUnreachableIsAnError(t *testing.T) {
	store := newDeactivatedStore()
	svc := newTestService(store)
	svc.lookup = func(context.Context, string) (*vortexidentity.User, error) { return nil, errors.New("timeout") }

	if outcome, err := svc.ApplyUserChanged(context.Background(), reactivated); err == nil {
		t.Fatalf("got outcome %q without an error", outcome)
	}
	if store.restored {
		t.Fatal("restored a user identity did not confirm")
	}

	svc.lookup = func(context.Context, string) (*vortexidentity.User, error) {
		return &vortexidentity.User{ID: "sub-1", Status: "active"}, nil
	}
	outcome, err := svc.ApplyUserChanged(context.Background(), reactivated)
	if err != nil || outcome != OutcomeRestored || !store.restored {
		t.Fatalf("retry: outcome %q, err %v, restored %v", outcome, err, store.restored)
	}
}

// The default read-back: identity's answer settles the event, no answer does not.
func TestRestore_DefaultConfirmation(t *testing.T) {
	cases := []struct {
		name     string
		secret   string
		status   int
		body     string
		wantErr  bool
		restored bool
	}{
		{name: "active", secret: "s", status: 200, body: `[{"id":"sub-1","status":"active"}]`, restored: true},
		{name: "suspended", secret: "s", status: 200, body: `[{"id":"sub-1","status":"suspended"}]`},
		{name: "unknown to identity", secret: "s", status: 200, body: `[]`},
		{name: "identity failing", secret: "s", status: 503, body: `{}`, wantErr: true},
		{name: "no secret configured", status: 200, body: `[]`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			t.Setenv("GALAXY_IDENTITY_URL", srv.URL)
			t.Setenv("GALAXY_INTERNAL_SERVICE_SECRET", tc.secret)
			t.Setenv("INTERNAL_SERVICE_SECRET", "")

			store := newDeactivatedStore()
			outcome, err := newTestService(store).ApplyUserChanged(context.Background(), reactivated)
			if (err != nil) != tc.wantErr || store.restored != tc.restored {
				t.Fatalf("outcome %q, err %v, restored %v", outcome, err, store.restored)
			}
		})
	}
}
