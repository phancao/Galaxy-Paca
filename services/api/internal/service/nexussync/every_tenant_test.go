package nexussync

// SPA-18298. The whole path against real databases is in
// test/e2e/identity_webhook_tenants_test.go; these pin what needs no database.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/database"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
)

// mirrorStore holds at most one account linked to "sub-1" and records the
// tenant each call ran as.
type mirrorStore struct {
	UserStore
	mu     sync.Mutex
	user   *userdom.User
	fail   error
	panics bool
	ranAs  map[string]bool
}

func linkedAccount() *mirrorStore {
	return &mirrorStore{user: &userdom.User{ID: uuid.New(), OIDCSub: "sub-1"}}
}

func lockedAccount() *mirrorStore {
	s := linkedAccount()
	now := time.Now()
	s.user.DeletedAt = &now
	s.user.DeactivationReason = userdom.DeactivatedByIdentity
	return s
}

func (s *mirrorStore) enter(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ranAs == nil {
		s.ranAs = map[string]bool{}
	}
	tenant, _ := database.TenantFrom(ctx)
	s.ranAs[tenant] = true
}

func (s *mirrorStore) FindByOIDCSub(ctx context.Context, sub string) (*userdom.User, error) {
	s.enter(ctx)
	if s.panics {
		panic("broken store")
	}
	if s.user == nil || s.user.DeletedAt != nil || s.user.OIDCSub != sub {
		return nil, userdom.ErrNotFound
	}
	return s.user, nil
}

func (s *mirrorStore) FindByEmail(context.Context, string) (*userdom.User, error) {
	return nil, userdom.ErrNotFound
}

func (s *mirrorStore) FindByOIDCSubIncludingDeleted(ctx context.Context, sub string) (*userdom.User, error) {
	s.enter(ctx)
	if s.user == nil || s.user.OIDCSub != sub {
		return nil, userdom.ErrNotFound
	}
	return s.user, nil
}

func (s *mirrorStore) CloseByIdentity(ctx context.Context, _ uuid.UUID, _ string) (bool, error) {
	s.enter(ctx)
	if s.fail != nil {
		return false, s.fail
	}
	now := time.Now()
	s.user.DeletedAt = &now
	s.user.DeactivationReason = userdom.DeactivatedByIdentity
	return true, nil
}

func (s *mirrorStore) ReopenByIdentity(ctx context.Context, _ uuid.UUID) (bool, error) {
	s.enter(ctx)
	if s.fail != nil {
		return false, s.fail
	}
	s.user.DeletedAt = nil
	return true, nil
}

func (s *mirrorStore) active() bool { return s.user.DeletedAt == nil }

func everyTenant(primary, beta, gamma UserStore) *EveryTenant {
	return NewEveryTenant(TenantMirror{"galaxy", primary},
		[]TenantMirror{{"beta", beta}, {"gamma", gamma}}, slog.New(slog.DiscardHandler))
}

var suspended = UserChanged{UserID: "sub-1", Status: "suspended"}

func TestEveryTenant_EachRunsUnderItsOwnKey(t *testing.T) {
	stores := map[string]*mirrorStore{"galaxy": linkedAccount(), "beta": linkedAccount(), "gamma": linkedAccount()}
	// What the multiplexer does for the webhook: the request is the primary's.
	ctx := database.WithTenant(context.Background(), "galaxy")

	outcome, err := everyTenant(stores["galaxy"], stores["beta"], stores["gamma"]).ApplyUserChanged(ctx, suspended)
	if err != nil || outcome != OutcomeDeprovisioned {
		t.Fatalf("outcome %q, err %v", outcome, err)
	}
	for tenant, s := range stores {
		if len(s.ranAs) != 1 || !s.ranAs[tenant] {
			t.Errorf("%s ran as %v", tenant, s.ranAs)
		}
		if s.active() {
			t.Errorf("%s: account still active", tenant)
		}
	}
}

func TestEveryTenant_AFailureIsReportedAndHoldsBackNoOther(t *testing.T) {
	for name, broken := range map[string]*mirrorStore{
		"error": {user: linkedAccount().user, fail: errors.New("database down")},
		"panic": {user: linkedAccount().user, panics: true},
	} {
		t.Run(name, func(t *testing.T) {
			primary, gamma := linkedAccount(), linkedAccount()
			_, err := everyTenant(primary, broken, gamma).ApplyUserChanged(context.Background(), suspended)
			if err == nil || !strings.Contains(err.Error(), `"beta"`) {
				t.Fatalf("err = %v, want one naming beta", err)
			}
			if primary.active() || gamma.active() {
				t.Error("a healthy tenant was not done")
			}
		})
	}
}

func TestEveryTenant_RestoreNeedsAnAnswerAndMembership(t *testing.T) {
	member := &vortexidentity.User{ID: "sub-1", Status: "active", Tenants: []string{"beta"}}
	cases := []struct {
		name                 string
		person               *vortexidentity.User
		lookupErr            error
		primary, beta, gamma bool
		outcome              Outcome
		wantErr              bool
	}{
		{name: "member of beta only", person: member, beta: true, outcome: OutcomeRestored},
		{name: "not active", person: &vortexidentity.User{ID: "sub-1", Status: "suspended", Tenants: []string{"beta"}}, outcome: OutcomeNoChange},
		{name: "unknown to identity", lookupErr: vortexidentity.ErrUnknownUser, outcome: OutcomeNoChange},
		{name: "identity unreachable", lookupErr: errors.New("timeout"), wantErr: true},
		{name: "no tenant list in the answer", person: &vortexidentity.User{ID: "sub-1", Status: "active"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			primary, beta, gamma := lockedAccount(), lockedAccount(), lockedAccount()
			all := everyTenant(primary, beta, gamma)
			asked := 0
			all.lookup = func(context.Context, string) (*vortexidentity.User, error) {
				asked++
				return tc.person, tc.lookupErr
			}
			outcome, err := all.ApplyUserChanged(context.Background(), UserChanged{UserID: "sub-1", Status: "active"})
			if (err != nil) != tc.wantErr || outcome != tc.outcome {
				t.Fatalf("outcome %q, err %v", outcome, err)
			}
			if primary.active() != tc.primary || beta.active() != tc.beta || gamma.active() != tc.gamma {
				t.Errorf("active: primary %v, beta %v, gamma %v", primary.active(), beta.active(), gamma.active())
			}
			if asked != 1 {
				t.Errorf("identity asked %d times", asked)
			}
		})
	}
}

// SPA-18987: leaving one company closes the account there and nowhere else, the
// primary included; without a readable answer nobody is closed.
func TestEveryTenant_AnActiveEventFollowsMembership(t *testing.T) {
	event := UserChanged{UserID: "sub-1", Status: "active"}
	cases := []struct {
		name                 string
		person               *vortexidentity.User
		lookupErr            error
		primary, beta, gamma bool
		wantErr              bool
	}{
		{name: "left the primary", person: &vortexidentity.User{Status: "active", Tenants: []string{"beta", "gamma"}}, beta: true, gamma: true},
		{name: "left beta", person: &vortexidentity.User{Status: "active", Tenants: []string{"galaxy", "gamma"}}, primary: true, gamma: true},
		{name: "belongs nowhere", person: &vortexidentity.User{Status: "active", Tenants: []string{}}},
		{name: "identity unreachable", lookupErr: errors.New("timeout"), primary: true, beta: true, gamma: true, wantErr: true},
		{name: "no tenant list in the answer", person: &vortexidentity.User{Status: "active"}, primary: true, beta: true, gamma: true, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			primary, beta, gamma := linkedAccount(), linkedAccount(), linkedAccount()
			all := everyTenant(primary, beta, gamma)
			all.lookup = func(context.Context, string) (*vortexidentity.User, error) { return tc.person, tc.lookupErr }
			if _, err := all.ApplyUserChanged(context.Background(), event); (err != nil) != tc.wantErr {
				t.Fatalf("err %v", err)
			}
			if primary.active() != tc.primary || beta.active() != tc.beta || gamma.active() != tc.gamma {
				t.Errorf("active: primary %v, beta %v, gamma %v", primary.active(), beta.active(), gamma.active())
			}
		})
	}
}

func TestEveryTenant_OnlyIdentitysOwnClosuresAreReopened(t *testing.T) {
	for _, reason := range []string{userdom.DeactivatedByAdmin, ""} {
		account := lockedAccount()
		account.user.DeactivationReason = reason
		all := everyTenant(account, &mirrorStore{}, &mirrorStore{})
		all.lookup = func(context.Context, string) (*vortexidentity.User, error) {
			return &vortexidentity.User{Status: "active", Tenants: []string{"galaxy"}}, nil
		}
		outcome, err := all.ApplyUserChanged(context.Background(), UserChanged{UserID: "sub-1", Status: "active"})
		if err != nil || outcome != OutcomeNoChange || account.active() {
			t.Errorf("reason %q: outcome %q, err %v, active %v", reason, outcome, err, account.active())
		}
	}
}

// Sending the event again cannot free a username, so it must not loop forever.
func TestEveryTenant_AReopeningThatCollidesIsSettledAndReported(t *testing.T) {
	account := lockedAccount()
	account.fail = userdom.ErrUsernameTaken
	all := everyTenant(account, &mirrorStore{}, &mirrorStore{})
	all.lookup = func(context.Context, string) (*vortexidentity.User, error) {
		return &vortexidentity.User{Status: "active", Tenants: []string{"galaxy"}}, nil
	}
	outcome, err := all.ApplyUserChanged(context.Background(), UserChanged{UserID: "sub-1", Status: "active"})
	if err != nil || outcome != OutcomeConflict || account.active() {
		t.Fatalf("outcome %q, err %v, active %v", outcome, err, account.active())
	}
}

func TestEveryTenant_NobodyByThatID(t *testing.T) {
	outcome, err := everyTenant(&mirrorStore{}, &mirrorStore{}, &mirrorStore{}).ApplyUserChanged(context.Background(), suspended)
	if err != nil || outcome != OutcomeNotProvisioned {
		t.Fatalf("outcome %q, err %v", outcome, err)
	}
}
