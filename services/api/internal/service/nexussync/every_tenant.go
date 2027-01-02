package nexussync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/Paca-AI/api/internal/platform/database"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
)

// TenantMirror is one tenant's user mirror: its code and its own user store.
type TenantMirror struct {
	Tenant string
	Users  UserStore
}

// EveryTenant applies an identity event to every tenant this process serves
// (SPA-18298). An event is about a person, not about a tenant, and identity
// sends it once per deployment; each tenant keeps its people in its own
// database.
//
// The primary follows the rules of Service unchanged. The others are stricter:
//
//   - only an exact oidc_sub link is matched, never the email: another
//     company's unlinked account with the same address is not known to be the
//     same person;
//   - an account is restored only when identity also lists the person as a
//     member of that tenant. Identity sends user.changed on membership changes
//     too, so "active" alone would reopen the account of someone who left.
type EveryTenant struct {
	tenants []tenantService
	lookup  func(ctx context.Context, userID string) (*vortexidentity.User, error)
}

type tenantService struct {
	code string
	*Service
}

// NewEveryTenant returns an EveryTenant over primary and the other tenants.
func NewEveryTenant(primary TenantMirror, others []TenantMirror, log *slog.Logger) *EveryTenant {
	e := &EveryTenant{lookup: lookupVortexUser}
	for i, m := range append([]TenantMirror{primary}, others...) {
		tenantLog := log
		if m.Tenant != "" {
			tenantLog = log.With("tenant", m.Tenant)
		}
		s := New(m.Users, tenantLog)
		s.linkedOnly = i > 0
		e.tenants = append(e.tenants, tenantService{code: m.Tenant, Service: s})
	}
	return e
}

// ApplyUserChanged applies evt to all tenants at once, so one slow or failing
// database holds back no other. Any failure is returned, which makes identity
// send the event again; the tenants already done are left as they are then.
func (e *EveryTenant) ApplyUserChanged(ctx context.Context, evt UserChanged) (Outcome, error) {
	// One question to identity per event, whatever the number of tenants.
	person := sync.OnceValues(func() (*vortexidentity.User, error) { return e.lookup(ctx, evt.UserID) })

	outcomes := make([]Outcome, len(e.tenants))
	errs := make([]error, len(e.tenants))
	var wg sync.WaitGroup
	for i, t := range e.tenants {
		wg.Go(func() {
			// A panic here would end the process, not just the request.
			defer func() {
				if p := recover(); p != nil {
					errs[i] = fmt.Errorf("nexussync: tenant %q: panic: %v", t.code, p)
				}
			}()
			// The request is bound to the primary; without its own key a
			// tenant's row-level security shows no row at all.
			tenantCtx := database.WithTenant(ctx, database.TenantKey(t.code))
			outcome, err := t.apply(tenantCtx, evt, func(context.Context, string) (bool, error) {
				u, err := person()
				if errors.Is(err, vortexidentity.ErrUnknownUser) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				return u.Active() && (!t.linkedOnly || u.MemberOf(t.code)), nil
			})
			if err != nil {
				err = fmt.Errorf("nexussync: tenant %q: %w", t.code, err)
			}
			outcomes[i], errs[i] = outcome, err
		})
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		return "", err
	}
	return combine(outcomes), nil
}

// combine reports what the event did overall: a change in any tenant, else an
// account that needed none, else nobody by that id anywhere.
func combine(outcomes []Outcome) Outcome {
	result := OutcomeNotProvisioned
	for _, o := range outcomes {
		switch o {
		case OutcomeDeprovisioned, OutcomeRestored:
			return o
		case OutcomeNoChange:
			result = o
		case OutcomeNotProvisioned:
		}
	}
	return result
}
