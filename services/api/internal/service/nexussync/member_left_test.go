package nexussync

// SPA-19181. What ends is decided in the database: test/e2e/member_left_test.go.
// These pin which tenant is asked and when an event counts as done.

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
)

// leaveStore is mirrorStore that records the events reaching the database.
type leaveStore struct {
	*mirrorStore
	ended []bool // stillMember of each
}

func (s *leaveStore) EndGrantsBefore(ctx context.Context, _ string, _ time.Time, stillMember bool) (userdom.EndedGrants, error) {
	s.enter(ctx)
	if s.fail != nil {
		return userdom.EndedGrants{}, s.fail
	}
	s.ended = append(s.ended, stillMember)
	return userdom.EndedGrants{}, nil
}

func leaver() *leaveStore {
	return &leaveStore{mirrorStore: &mirrorStore{user: &userdom.User{ID: uuid.New(), OIDCSub: "sub-1"}}}
}

func answering(e *EveryTenant, person *vortexidentity.User, err error) *EveryTenant {
	for _, t := range e.tenants {
		t.lookup = func(context.Context, string) (*vortexidentity.User, error) { return person, err }
	}
	return e
}

func leftFrom(tenant string) MemberLeft {
	return MemberLeft{UserID: "sub-1", Tenant: tenant, LeftAt: time.Now()}
}

func TestMemberLeft_OnlyTheEventsTenantUnderItsOwnKey(t *testing.T) {
	primary, beta, gamma := leaver(), leaver(), leaver()
	e := answering(everyTenant(primary, beta, gamma),
		&vortexidentity.User{ID: "sub-1", Status: "active", Tenants: []string{"galaxy"}}, nil)
	if err := e.ApplyMemberLeft(context.Background(), leftFrom(" Beta")); err != nil {
		t.Fatal(err)
	}
	if len(beta.ended) != 1 || beta.ended[0] {
		t.Errorf("beta: %v, want one call for somebody who is not a member", beta.ended)
	}
	if len(beta.ranAs) != 1 || !beta.ranAs["beta"] {
		t.Errorf("beta ran as %v", beta.ranAs)
	}
	if len(primary.ranAs)+len(gamma.ranAs) != 0 {
		t.Errorf("another tenant was read: galaxy %v, gamma %v", primary.ranAs, gamma.ranAs)
	}
}

func TestMemberLeft_DoneOnlyWhenItIs(t *testing.T) {
	member := &vortexidentity.User{ID: "sub-1", Status: "active", Tenants: []string{"beta"}}
	stranger := leaver()
	stranger.user = nil
	broken := leaver()
	broken.fail = errors.New("database down")

	for _, c := range []struct {
		name    string
		store   *leaveStore
		tenant  string
		person  *vortexidentity.User
		err     error
		wantErr bool
		ended   int
	}{
		{"a member now", leaver(), "beta", member, nil, false, 1},
		{"no longer known to identity", leaver(), "beta", nil, vortexidentity.ErrUnknownUser, false, 1},
		{"identity does not answer", leaver(), "beta", nil, errors.New("503"), true, 0},
		{"an answer without tenants", leaver(), "beta", &vortexidentity.User{ID: "sub-1", Status: "active"}, nil, true, 0},
		{"the database fails", broken, "beta", member, nil, true, 0},
		{"no account, identity not needed", stranger, "beta", nil, errors.New("503"), false, 0},
		{"a tenant not served here", leaver(), "delta", nil, errors.New("503"), false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := answering(everyTenant(leaver(), c.store, leaver()), c.person, c.err)
			if err := e.ApplyMemberLeft(context.Background(), leftFrom(c.tenant)); (err != nil) != c.wantErr {
				t.Errorf("err = %v, want one: %v", err, c.wantErr)
			}
			if len(c.store.ended) != c.ended {
				t.Errorf("reached the database %d times, want %d", len(c.store.ended), c.ended)
			}
		})
	}
}

// The single tenant of a deployment without a name may well be the one the event
// is about, so it is not "not served".
func TestMemberLeft_ANamelessTenantIsNotConfirmed(t *testing.T) {
	store := leaver()
	quiet := slog.New(slog.DiscardHandler)
	every := answering(NewEveryTenant(TenantMirror{"", store}, nil, quiet),
		&vortexidentity.User{ID: "sub-1", Status: "active", Tenants: []string{"galaxy"}}, nil)
	for name, e := range map[string]interface {
		ApplyMemberLeft(ctx context.Context, evt MemberLeft) error
	}{
		"every tenant": every,
		"one service":  every.tenants[0],
	} {
		if err := e.ApplyMemberLeft(context.Background(), leftFrom("galaxy")); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if len(store.ended) != 0 {
		t.Error("something was ended")
	}
}
