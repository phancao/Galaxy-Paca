package nexussync

import (
	"context"
	"errors"
	"fmt"
	"time"

	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/database"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
)

// MemberLeft carries a tenant.member.left event: the person left one tenant at
// LeftAt. They may have returned since, and the event may be late or repeated.
type MemberLeft struct {
	UserID string // a Vortex user id, as in users.oidc_sub
	Tenant string
	LeftAt time.Time
}

// ApplyMemberLeft ends what the person was given in the event's tenant before
// they left it (SPA-19181). No other tenant is read or changed. A nil error
// means all of it is done, also when there was nothing to end: a tenant this
// process does not serve holds nothing here.
//
// On a deployment whose single tenant has no name nobody can tell whose event
// it is, so that is an error and never "not served".
func (e *EveryTenant) ApplyMemberLeft(ctx context.Context, evt MemberLeft) error {
	for _, t := range e.tenants {
		if t.tenant == "" || database.TenantKey(t.tenant) == database.TenantKey(evt.Tenant) {
			return t.ApplyMemberLeft(database.WithTenant(ctx, database.TenantKey(t.tenant)), evt)
		}
	}
	e.log.Info("nexussync: tenant.member.left names a tenant this process does not serve",
		"event_tenant", evt.Tenant, "vortex_user_id", evt.UserID)
	return nil
}

// ApplyMemberLeft is EveryTenant.ApplyMemberLeft for this one tenant.
//
// The time of each grant decides what ends, never whether the person is a member
// now. Identity is asked only whether the account itself stays open; when it does
// not answer nothing changes and the event is sent again. Reopening a closed
// account is left to user.changed and the sign-in.
func (s *Service) ApplyMemberLeft(ctx context.Context, evt MemberLeft) error {
	if s.tenant == "" {
		return errors.New("nexussync: tenant.member.left: this deployment's tenant has no name (OIDC_TENANT)")
	}
	_, err := s.users.FindByOIDCSubIncludingDeleted(ctx, evt.UserID)
	if errors.Is(err, userdom.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	person, err := s.lookup(ctx, evt.UserID)
	member, err := vortexidentity.Membership(person, err, s.tenant)
	if err != nil {
		return fmt.Errorf("nexussync: tenant %q: read membership: %w", s.tenant, err)
	}
	ended, err := s.users.EndGrantsBefore(ctx, evt.UserID, evt.LeftAt, member)
	if err != nil {
		return fmt.Errorf("nexussync: tenant %q: %w", s.tenant, err)
	}
	s.log.Info("nexussync: applied tenant.member.left",
		"vortex_user_id", evt.UserID, "left_at", evt.LeftAt, "member_now", member, "ended", ended)
	return nil
}
