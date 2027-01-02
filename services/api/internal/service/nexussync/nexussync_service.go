// Package nexussync applies Vortex→Paca identity-sync events (ADR-040 §3.3).
//
// The Vortex identity service is authoritative for every user Paca mirrors
// (ADR-040 §2); this service converges the local users table on the
// user.changed lifecycle signal. status != "active" or deleted == true closes
// the account at once. status == "active" is only a hint that something about
// the person changed: what they may use is read from identity at that moment,
// and the account is closed or reopened to match (SPA-18987).  Group / grant / app-admin
// events do not apply — Paca mirrors no groups, dataset grants, or per-app
// admin flags — and are acknowledged by the transport layer without reaching
// this service.
package nexussync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/platform/vortexidentity"
)

// UserStore is the persistence contract nexussync needs.  It is implemented
// by the postgres UserRepository (user_repository.go + the ADR-040 extensions
// in user_nexus_repository.go).
type UserStore interface {
	FindByOIDCSub(ctx context.Context, sub string) (*userdom.User, error)
	FindByEmail(ctx context.Context, email string) (*userdom.User, error)
	FindByOIDCSubIncludingDeleted(ctx context.Context, sub string) (*userdom.User, error)
	// CloseByIdentity and ReopenByIdentity: see userdom.DeactivationStore.
	CloseByIdentity(ctx context.Context, id uuid.UUID, sub string) (bool, error)
	ReopenByIdentity(ctx context.Context, id uuid.UUID) (bool, error)
	// EndGrantsBefore ends what the person was given here before leftAt, all or
	// nothing, and closes their open account unless stillMember.
	EndGrantsBefore(ctx context.Context, sub string, leftAt time.Time, stillMember bool) (userdom.EndedGrants, error)
}

// UserChanged carries the ADR-040 §3.2 user.changed payload.  UserID is the
// Vortex user id — the same value stored in users.oidc_sub by the OIDC SSO
// login and directory-sync paths.
type UserChanged struct {
	UserID  string
	Email   string
	Status  string
	Deleted bool
}

// Outcome describes what applying an event did; the transport layer echoes it
// verbatim in the webhook response body.
type Outcome string

// Outcomes of ApplyUserChanged.
const (
	OutcomeDeprovisioned  Outcome = "deprovisioned"
	OutcomeRestored       Outcome = "restored"
	OutcomeNotProvisioned Outcome = "not provisioned"
	OutcomeNoChange       Outcome = "no change"
	// OutcomeConflict: the person is back, but another open account took their
	// username, email or subject meanwhile. Sending the event again cannot
	// settle that; an administrator has to.
	OutcomeConflict Outcome = "conflict"
)

// Service applies identity-sync events to the local user mirror.
type Service struct {
	users UserStore
	log   *slog.Logger
	// tenant is the code whose membership decides. Empty on a deployment with
	// one nameless tenant, where the account status decides.
	tenant string
	// lookup asks identity about a person; a field so tests can stub it.
	lookup lookupFunc
	// linkedOnly matches accounts by oidc_sub and never by email. Set for every
	// tenant but the primary (EveryTenant).
	linkedOnly bool
}

// lookupFunc is vortexidentity.Client.LookupUser.
type lookupFunc func(ctx context.Context, userID string) (*vortexidentity.User, error)

// New returns a configured nexussync Service.
func New(users UserStore, log *slog.Logger) *Service {
	return &Service{users: users, log: log, lookup: lookupVortexUser}
}

// ApplyUserChanged converges the local mirror on a verified user.changed
// event: close on deleted/non-active status, follow identity on active.
func (s *Service) ApplyUserChanged(ctx context.Context, evt UserChanged) (Outcome, error) {
	return s.apply(ctx, evt, s.lookup)
}

func (s *Service) apply(ctx context.Context, evt UserChanged, lookup lookupFunc) (Outcome, error) {
	if evt.UserID == "" {
		return "", fmt.Errorf("nexussync: user.changed event has no user_id")
	}
	if evt.Deleted || evt.Status != "active" {
		return s.deprovision(ctx, evt)
	}
	return s.follow(ctx, evt, lookup)
}

// deprovision deactivates the mirrored user via the soft-delete flag —
// deleted_at is Paca's only deactivation mechanism (there is no status/active
// column), and the admin DELETE path sets the same flag, so every
// active-only query (login, JIT resolution, listings) stops seeing the row
// at once.
//
// Session kill (ADR-040 §3.3.3b): Paca mints its own stateless JWT session
// pair (auth.Service.IssueSession).  Setting deleted_at cuts the refresh path
// immediately — Refresh re-loads the user via FindByID, which filters
// deleted_at IS NULL, so every subsequent rotation fails with
// ErrSessionInvalidated — and Vortex RS256 bearer tokens die the same way
// (galaxyauth resolves them per-request through FindByOIDCSub, same filter).
// The already-issued *access* token cannot be revoked server-side: the
// redis RefreshTokenStore is keyed by session familyID/jti with no
// user→family index, and access-token verification (middleware.Authn) is
// pure JWT with no blocklist.  Rather than inventing revocation
// infrastructure here, the residual exposure is bounded by JWT_ACCESS_TTL
// (default 15m) — the access token simply expires and can never be refreshed.
func (s *Service) deprovision(ctx context.Context, evt UserChanged) (Outcome, error) {
	u, err := s.resolve(ctx, evt)
	if errors.Is(err, userdom.ErrNotFound) {
		// Never provisioned locally, or already deactivated — both are
		// converged states; the push is acknowledged so identity does not
		// log a delivery failure for a benign no-op.
		return OutcomeNotProvisioned, nil
	}
	if err != nil {
		return "", err
	}
	if u.IsService {
		// Service/bridge accounts (ADR-038, users.is_service) are Paca
		// infrastructure, not Vortex-mirrored humans — never let an email
		// coincidence deprovision one.
		s.log.Warn("nexussync: ignoring user.changed for service account",
			"user_id", u.ID, "username", u.Username, "vortex_user_id", evt.UserID)
		return OutcomeNoChange, nil
	}
	if _, err := s.users.CloseByIdentity(ctx, u.ID, evt.UserID); err != nil {
		return "", fmt.Errorf("nexussync: deprovision user %s: %w", u.ID, err)
	}
	s.log.Info("nexussync: deprovisioned user",
		"user_id", u.ID, "username", u.Username,
		"vortex_user_id", evt.UserID, "vortex_status", evt.Status, "vortex_deleted", evt.Deleted)
	return OutcomeDeprovisioned, nil
}

// follow brings the person's account in line with what identity says now.
//
// The event itself decides nothing here: it carries no version, so a delayed
// one cannot be told from a fresh one. Reading identity makes the delay
// harmless, and it is also how someone who left this tenant but is still active
// elsewhere is closed here only.
//
// Only an exact oidc_sub link is honored, never the email: membership belongs
// to a Vortex person. Only an account closed on identity's word is reopened;
// one an admin closed, or one closed before reasons were recorded, waits for an
// admin. When identity cannot be asked nothing changes and the error goes back,
// so the event is sent again (SPA-18269).
func (s *Service) follow(ctx context.Context, evt UserChanged, lookup lookupFunc) (Outcome, error) {
	u, err := s.users.FindByOIDCSubIncludingDeleted(ctx, evt.UserID)
	if errors.Is(err, userdom.ErrNotFound) {
		// Nothing mirrored for this subject; the user will be JIT-provisioned
		// on their next SSO login (galaxyauth.ResolveOIDCUser).
		return OutcomeNotProvisioned, nil
	}
	if err != nil {
		return "", err
	}
	if u.IsService {
		return OutcomeNoChange, nil
	}
	closed := u.DeletedAt != nil
	if closed && u.DeactivationReason != userdom.DeactivatedByIdentity {
		s.log.Info("nexussync: account stays closed — it was not closed by identity",
			"user_id", u.ID, "vortex_user_id", evt.UserID, "reason", u.DeactivationReason)
		return OutcomeNoChange, nil
	}

	person, err := lookup(ctx, evt.UserID)
	member, err := vortexidentity.Membership(person, err, s.tenant)
	if err != nil {
		return "", fmt.Errorf("nexussync: read membership of user %s: %w", u.ID, err)
	}
	switch {
	case member && closed:
		return s.reopen(ctx, evt, u)
	case !member && !closed:
		if _, err := s.users.CloseByIdentity(ctx, u.ID, evt.UserID); err != nil {
			return "", fmt.Errorf("nexussync: close user %s: %w", u.ID, err)
		}
		s.log.Info("nexussync: closed account — identity lists no active membership here",
			"user_id", u.ID, "username", u.Username, "vortex_user_id", evt.UserID)
		return OutcomeDeprovisioned, nil
	default:
		return OutcomeNoChange, nil
	}
}

func (s *Service) reopen(ctx context.Context, evt UserChanged, u *userdom.User) (Outcome, error) {
	reopened, err := s.users.ReopenByIdentity(ctx, u.ID)
	if errors.Is(err, userdom.ErrIdentityTaken) || errors.Is(err, userdom.ErrUsernameTaken) {
		s.log.Error("nexussync: cannot reopen account — an open account holds its username, email or subject; an administrator must resolve it",
			"user_id", u.ID, "username", u.Username, "vortex_user_id", evt.UserID, "error", err)
		return OutcomeConflict, nil
	}
	if err != nil {
		return "", fmt.Errorf("nexussync: reopen user %s: %w", u.ID, err)
	}
	if !reopened {
		return OutcomeNoChange, nil // reopened by someone else, or closed by an admin meanwhile
	}
	s.log.Info("nexussync: restored user",
		"user_id", u.ID, "username", u.Username, "vortex_user_id", evt.UserID)
	return OutcomeRestored, nil
}

// resolve maps the event to a local active user: the oidc_sub link wins
// (users.oidc_sub stores the Vortex user id); an active account with the
// event's email is the fallback so users who were mirrored before being
// SSO-linked are still deprovisioned. An account linked to ANOTHER Vortex id is
// somebody else who now holds that address, never a fallback. With linkedOnly
// there is no fallback at all.
func (s *Service) resolve(ctx context.Context, evt UserChanged) (*userdom.User, error) {
	u, err := s.users.FindByOIDCSub(ctx, evt.UserID)
	if err == nil {
		return u, nil
	}
	if !errors.Is(err, userdom.ErrNotFound) {
		return nil, err
	}
	if evt.Email == "" || s.linkedOnly {
		return nil, userdom.ErrNotFound
	}
	u, err = s.users.FindByEmail(ctx, evt.Email)
	if err == nil && u.OIDCSub != "" {
		return nil, userdom.ErrNotFound
	}
	return u, err
}

// lookupVortexUser is the default question to identity (ADR-040 audit #3): GET
// /internal/users?ids=<id> with X-Service-Secret, through the shared
// vortexidentity client and the GALAXY_* identity env.
func lookupVortexUser(ctx context.Context, userID string) (*vortexidentity.User, error) {
	return vortexidentity.FromEnv().LookupUser(ctx, userID)
}
