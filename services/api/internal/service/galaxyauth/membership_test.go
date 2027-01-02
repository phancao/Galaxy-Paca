package galaxyauth

// SPA-18987: a returning person gets their own account back, never a second one.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
	"github.com/Paca-AI/api/internal/service/membership"
)

func (m *memUserStore) ReopenByIdentity(_ context.Context, id uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.users {
		if u.ID == id && u.DeletedAt != nil && u.DeactivationReason == userdom.DeactivatedByIdentity {
			u.DeletedAt, u.DeactivationReason = nil, ""
			return true, nil
		}
	}
	return false, nil
}

type oneAnswer struct {
	person *vortexidentity.User
	err    error
}

func (a oneAnswer) LookupUser(context.Context, string) (*vortexidentity.User, error) {
	return a.person, a.err
}

func TestResolveOIDCUser_ReturningPerson(t *testing.T) {
	member := oneAnswer{person: &vortexidentity.User{Status: "active", Tenants: []string{"acme"}}}
	elsewhere := oneAnswer{person: &vortexidentity.User{Status: "active", Tenants: []string{"other"}}}
	cases := []struct {
		name   string
		reason string
		answer oneAnswer
		want   error
	}{
		{"closed when they left", userdom.DeactivatedByIdentity, member, nil},
		{"closed by an admin", userdom.DeactivatedByAdmin, member, userdom.ErrDeactivated},
		{"closed for an unknown reason", "", member, userdom.ErrDeactivated},
		{"still not a member", userdom.DeactivatedByIdentity, elsewhere, domainauth.ErrNotMember},
		{"identity silent", userdom.DeactivatedByIdentity, oneAnswer{err: errors.New("timeout")}, domainauth.ErrMembershipUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemUserStore()
			now := time.Now()
			old := &userdom.User{ID: uuid.New(), Username: "alice", DeletedAt: &now, DeactivationReason: tc.reason}
			store.users = append(store.users, old)
			store.oidcSub[old.ID] = "sub-1"

			svc := newTestService(store, true).WithMembership(membership.NewGate("acme", tc.answer, store))
			u, err := svc.ResolveOIDCUser(context.Background(), Identity{Subject: "sub-1", Email: "alice@example.test"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.want == nil && u.ID != old.ID {
				t.Errorf("signed in to %s, want their own account %s", u.ID, old.ID)
			}
			if store.count() != 1 {
				t.Errorf("%d accounts for one person", store.count())
			}
		})
	}
}

// An account that is still open is no way around the membership, and neither is
// having none yet.
func TestResolveOIDCUser_SignInNeedsMembership(t *testing.T) {
	store := newMemUserStore()
	open := &userdom.User{ID: uuid.New(), Username: "alice"}
	store.users = append(store.users, open)
	store.oidcSub[open.ID] = "sub-1"
	elsewhere := oneAnswer{person: &vortexidentity.User{Status: "active", Tenants: []string{"other"}}}
	svc := newTestService(store, true).WithMembership(membership.NewGate("acme", elsewhere, store))

	for _, subject := range []string{"sub-1", "sub-new"} {
		if _, err := svc.ResolveOIDCUser(context.Background(), Identity{Subject: subject}); !errors.Is(err, domainauth.ErrNotMember) {
			t.Errorf("%s: %v", subject, err)
		}
	}
	if store.count() != 1 {
		t.Errorf("an account was created for a non-member")
	}
}
