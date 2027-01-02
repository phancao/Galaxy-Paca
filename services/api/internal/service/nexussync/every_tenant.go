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
// Every tenant follows its own membership: identity sends user.changed on
// membership changes too, so a person who leaves one company is closed there and
// stays open everywhere else (SPA-18987).
//
// The primary alone also matches an unlinked account by email. In another
// company an unlinked account with the same address is not known to be the same
// person.
type EveryTenant struct {
	tenants []*Service
	lookup  lookupFunc
	log     *slog.Logger
}

// NewEveryTenant returns an EveryTenant over primary and the other tenants.
func NewEveryTenant(primary TenantMirror, others []TenantMirror, log *slog.Logger) *EveryTenant {
	e := &EveryTenant{lookup: lookupVortexUser, log: log}
	for i, m := range append([]TenantMirror{primary}, others...) {
		tenantLog := log
		if m.Tenant != "" {
			tenantLog = log.With("tenant", m.Tenant)
		}
		s := New(m.Users, tenantLog)
		s.tenant = m.Tenant
		s.linkedOnly = i > 0
		e.tenants = append(e.tenants, s)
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
					errs[i] = fmt.Errorf("nexussync: tenant %q: panic: %v", t.tenant, p)
				}
			}()
			// The request is bound to the primary; without its own key a
			// tenant's row-level security shows no row at all.
			tenantCtx := database.WithTenant(ctx, database.TenantKey(t.tenant))
			outcome, err := t.apply(tenantCtx, evt, func(context.Context, string) (*vortexidentity.User, error) {
				return person()
			})
			if err != nil {
				err = fmt.Errorf("nexussync: tenant %q: %w", t.tenant, err)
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
// account that needs an administrator, else one that needed no change, else
// nobody by that id anywhere.
func combine(outcomes []Outcome) Outcome {
	result := OutcomeNotProvisioned
	for _, o := range outcomes {
		switch o {
		case OutcomeDeprovisioned, OutcomeRestored:
			return o
		case OutcomeConflict:
			result = o
		case OutcomeNoChange:
			if result != OutcomeConflict {
				result = o
			}
		case OutcomeNotProvisioned:
		}
	}
	return result
}
