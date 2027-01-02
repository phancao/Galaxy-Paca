package membership

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
)

// directory answers with whatever it currently holds.
type directory struct {
	person *vortexidentity.User
	err    error
	asked  int
}

func (d *directory) LookupUser(context.Context, string) (*vortexidentity.User, error) {
	d.asked++
	return d.person, d.err
}

func memberOf(tenants ...string) *vortexidentity.User {
	return &vortexidentity.User{Status: "active", Tenants: tenants}
}

const personID = "5d3c1f0e-7a52-4c38-9a53-0c1f5e2b7a10"

var person = &userdom.User{ID: uuid.New(), OIDCSub: personID}

func TestCheck_ReadsTheMembershipTable(t *testing.T) {
	cases := []struct {
		name string
		dir  directory
		want error
	}{
		{"member", directory{person: memberOf("acme")}, nil},
		{"guest whose home is another company", directory{person: memberOf("home", "acme")}, nil},
		{"member elsewhere only", directory{person: memberOf("home")}, domainauth.ErrNotMember},
		{"empty tenant list", directory{person: &vortexidentity.User{Status: "active", Tenants: []string{}}}, domainauth.ErrNotMember},
		{"answer without a tenant list", directory{person: &vortexidentity.User{Status: "active"}}, domainauth.ErrMembershipUnavailable},
		{"suspended", directory{person: &vortexidentity.User{Status: "suspended", Tenants: []string{"acme"}}}, domainauth.ErrNotMember},
		{"unknown to identity", directory{err: vortexidentity.ErrUnknownUser}, domainauth.ErrNotMember},
		{"no answer", directory{err: errors.New("timeout")}, domainauth.ErrMembershipUnavailable},
		{"no secret", directory{err: vortexidentity.ErrNotConfigured}, domainauth.ErrMembershipUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := NewGate("acme", &tc.dir, nil).Check(context.Background(), person); !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestCheck_AccountsThatAreNoVortexPersonPassUnasked(t *testing.T) {
	dir := &directory{err: errors.New("must not be asked")}
	gate := NewGate("acme", dir, nil)
	for name, u := range map[string]*userdom.User{
		"never linked":    {ID: uuid.New()},
		"service account": {ID: uuid.New(), OIDCSub: personID, IsService: true},
		// Identity answers 400 for these, which would be 503 for ever.
		"no Vortex id": {ID: uuid.New(), OIDCSub: "galaxy-tasks-agent"},
	} {
		if err := gate.Check(context.Background(), u); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	var none *Gate // a deployment without Vortex
	if err := none.Check(context.Background(), person); err != nil {
		t.Errorf("no gate: %v", err)
	}
	if dir.asked != 0 {
		t.Errorf("identity asked %d times", dir.asked)
	}
}

func TestCheckOrRecall(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	dir := &directory{err: errors.New("timeout")}
	gate := NewGate("acme", dir, nil)
	gate.now = func() time.Time { return now }
	want := func(step string, want error) {
		t.Helper()
		if err := gate.CheckOrRecall(ctx, person); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", step, err, want)
		}
	}
	down := func() { dir.person, dir.err = nil, errors.New("timeout") }

	want("never answered yet", domainauth.ErrMembershipUnavailable)
	dir.person, dir.err = memberOf("acme"), nil
	want("member", nil)
	down()
	now = now.Add(5 * time.Minute)
	want("five minutes old", nil)
	now = now.Add(time.Second)
	want("older than five minutes", domainauth.ErrMembershipUnavailable)

	dir.person, dir.err = memberOf("acme"), nil
	want("member again", nil)
	now = now.Add(time.Second)
	dir.person = memberOf("home")
	want("left: the remembered yes does not hide it", domainauth.ErrNotMember)
	down()
	want("left, then identity goes silent", domainauth.ErrMembershipUnavailable)

	// Only keys may live on memory: a session refresh asks or waits.
	dir.person, dir.err = memberOf("acme"), nil
	now = now.Add(time.Second)
	want("back", nil)
	down()
	if err := gate.Check(ctx, person); !errors.Is(err, domainauth.ErrMembershipUnavailable) {
		t.Errorf("Check used the remembered answer: %v", err)
	}
}

// A slow "yes" that was asked for before a "no" must not overwrite it.
func TestRemember_KeepsTheAnswerToTheLatestQuestion(t *testing.T) {
	gate := NewGate("acme", &directory{}, nil)
	now := time.Now()
	gate.remember(personID, answer{askedAt: now, member: false})
	gate.remember(personID, answer{askedAt: now.Add(-time.Second), member: true})
	if gate.recall(personID) {
		t.Error("an older yes replaced a newer no")
	}
}

// accounts holds one account.
type accounts struct{ user *userdom.User }

func (a *accounts) FindByOIDCSubIncludingDeleted(context.Context, string) (*userdom.User, error) {
	if a.user == nil {
		return nil, userdom.ErrNotFound
	}
	u := *a.user
	return &u, nil
}

func (a *accounts) ReopenByIdentity(context.Context, uuid.UUID) (bool, error) {
	if a.user.DeactivationReason != userdom.DeactivatedByIdentity {
		return false, nil
	}
	a.user.DeletedAt, a.user.DeactivationReason = nil, ""
	return true, nil
}

func TestReopen(t *testing.T) {
	closedFor := func(reason string) *userdom.User {
		now := time.Now()
		return &userdom.User{ID: uuid.New(), OIDCSub: personID, DeletedAt: &now, DeactivationReason: reason}
	}
	cases := []struct {
		name string
		user *userdom.User
		dir  directory
		want error
	}{
		{"returning member", closedFor(userdom.DeactivatedByIdentity), directory{person: memberOf("acme")}, nil},
		{"not back yet", closedFor(userdom.DeactivatedByIdentity), directory{person: memberOf("home")}, domainauth.ErrNotMember},
		{"no answer", closedFor(userdom.DeactivatedByIdentity), directory{err: errors.New("timeout")}, domainauth.ErrMembershipUnavailable},
		{"closed by an admin", closedFor(userdom.DeactivatedByAdmin), directory{person: memberOf("acme")}, userdom.ErrDeactivated},
		{"closed for an unknown reason", closedFor(""), directory{person: memberOf("acme")}, userdom.ErrDeactivated},
		{"never had one", nil, directory{person: memberOf("acme")}, userdom.ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &accounts{user: tc.user}
			u, err := NewGate("acme", &tc.dir, store).Reopen(context.Background(), personID)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.want == nil && (u.ID != tc.user.ID || u.DeletedAt != nil) {
				t.Errorf("got %+v, want the same account, open", u)
			}
			if tc.want != nil && tc.user != nil && store.user.DeletedAt == nil {
				t.Error("the account was opened all the same")
			}
		})
	}
}
