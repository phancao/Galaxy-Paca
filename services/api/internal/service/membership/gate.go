// Package membership answers one question for every way into a Paca tenant: is
// the owner of this account an active member of the tenant right now?
// (SPA-18987)
//
// Identity's membership table decides, not the person's home tenant, so a guest
// from another company is a member like any other. An answer Identity did not
// give is never read as "no": it is ErrMembershipUnavailable.
package membership

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
)

const (
	// askTimeout bounds one question. It is asked while a person waits.
	askTimeout = 3 * time.Second
	// rememberFor is how long a "yes" may stand in for an Identity that does
	// not answer, for credentials that are checked on every request.
	rememberFor = 5 * time.Minute
)

// Directory is Identity. Implemented by *vortexidentity.Client.
type Directory interface {
	LookupUser(ctx context.Context, userID string) (*vortexidentity.User, error)
}

// Store is what reopening an account needs. Implemented by the postgres
// UserRepository.
type Store interface {
	FindByOIDCSubIncludingDeleted(ctx context.Context, sub string) (*userdom.User, error)
	ReopenByIdentity(ctx context.Context, id uuid.UUID) (bool, error)
}

// Gate checks memberships of one tenant. A nil *Gate admits everyone: that is a
// deployment without Vortex, where nobody can be asked.
type Gate struct {
	tenant    string
	directory Directory
	store     Store
	now       func() time.Time

	mu sync.Mutex
	// answers holds the answer to the latest question per subject.
	answers map[string]answer
}

type answer struct {
	askedAt time.Time
	member  bool
}

// NewGate returns the Gate of tenant.
func NewGate(tenant string, directory Directory, store Store) *Gate {
	return &Gate{tenant: tenant, directory: directory, store: store, now: time.Now, answers: map[string]answer{}}
}

// Check asks Identity about the owner of u. It returns nil for a member,
// ErrNotMember, or ErrMembershipUnavailable.
//
// Accounts that are not a Vortex person have no membership to ask about, and
// pass.
func (g *Gate) Check(ctx context.Context, u *userdom.User) error {
	if !u.IsVortexPerson() {
		return nil
	}
	return g.CheckSubject(ctx, u.OIDCSub)
}

// CheckSubject is Check for a Vortex user id.
func (g *Gate) CheckSubject(ctx context.Context, subject string) error {
	if g == nil {
		return nil
	}
	askedAt := g.now()
	askCtx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	person, err := g.directory.LookupUser(askCtx, subject)
	member, err := vortexidentity.Membership(person, err, g.tenant)
	if err != nil {
		return fmt.Errorf("%w: %w", domainauth.ErrMembershipUnavailable, err)
	}
	g.remember(subject, answer{askedAt: askedAt, member: member})
	if !member {
		return domainauth.ErrNotMember
	}
	return nil
}

// CheckOrRecall is Check, except that while Identity does not answer, a "yes"
// not older than rememberFor still counts. It is for credentials that are checked
// on every request: API keys and platform bearer tokens. Identity is asked every time, so a
// "no" takes effect at once.
func (g *Gate) CheckOrRecall(ctx context.Context, u *userdom.User) error {
	err := g.Check(ctx, u)
	if errors.Is(err, domainauth.ErrMembershipUnavailable) && g.recall(u.OIDCSub) {
		return nil
	}
	return err
}

// remember keeps a unless a later question was already answered.
func (g *Gate) remember(subject string, a answer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if known, ok := g.answers[subject]; !ok || a.askedAt.After(known.askedAt) {
		g.answers[subject] = a
	}
}

func (g *Gate) recall(subject string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	a, ok := g.answers[subject]
	return ok && a.member && g.now().Sub(a.askedAt) <= rememberFor
}

// Reopen gives a returning person their own account back. It returns
// userdom.ErrNotFound when the person never had one here, and
// userdom.ErrDeactivated when the account was not closed on Identity's word.
// Identity must confirm the membership first.
func (g *Gate) Reopen(ctx context.Context, subject string) (*userdom.User, error) {
	u, err := g.store.FindByOIDCSubIncludingDeleted(ctx, subject)
	if err != nil {
		return nil, err
	}
	if u.DeletedAt == nil {
		return u, nil
	}
	if u.DeactivationReason != userdom.DeactivatedByIdentity {
		return nil, userdom.ErrDeactivated
	}
	if err := g.CheckSubject(ctx, subject); err != nil {
		return nil, err
	}
	if _, err := g.store.ReopenByIdentity(ctx, u.ID); err != nil {
		return nil, fmt.Errorf("membership: reopen account %s: %w", u.ID, err)
	}
	// Read again: another request may have reopened it, or an admin closed it.
	u, err = g.store.FindByOIDCSubIncludingDeleted(ctx, subject)
	if err != nil {
		return nil, err
	}
	if u.DeletedAt != nil {
		return nil, userdom.ErrDeactivated
	}
	return u, nil
}
