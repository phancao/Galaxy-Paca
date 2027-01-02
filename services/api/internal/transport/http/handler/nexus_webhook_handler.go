package handler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Paca-AI/api/internal/apierr"
	"github.com/Paca-AI/api/internal/service/nexussync"
	"github.com/Paca-AI/api/internal/transport/http/httpx"
	"github.com/Paca-AI/api/internal/transport/http/presenter"
)

const (
	// nexusSignatureHeader / nexusTimestampHeader carry the ADR-040 §3.1
	// delivery signature: hex HMAC-SHA256 over "<ts>." + raw body.
	nexusSignatureHeader = "X-Nexus-Signature"
	nexusTimestampHeader = "X-Nexus-Timestamp"
	// nexusMaxClockDrift is the replay bound mandated by ADR-040 §3.3.1:
	// deliveries whose timestamp is more than five minutes from now are
	// rejected.
	nexusMaxClockDrift = 5 * time.Minute
	// nexusMaxBodyBytes bounds the webhook body read; identity events are a
	// few hundred bytes, so 1 MiB is generous.
	nexusMaxBodyBytes = 1 << 20
	// nexusReplayTTL is the ADR-040 §audit-#1 replay window: an event `_id`
	// applied within this window is dropped as a duplicate.
	nexusReplayTTL = 10 * time.Minute
)

// claimState is what replayGuard.claim answers for an event id.
type claimState int

const (
	claimNew     claimState = iota // the caller applies the event
	claimPending                   // another request is applying it right now
	claimDone                      // it was applied within nexusReplayTTL
)

// replayGuard remembers event ids (ADR-040 audit #1). An id counts as handled
// only AFTER its event was applied (SPA-18269): claim marks it as being
// applied, finish turns that into "done" or gives the id back when applying
// failed, so identity's outbox retry of the same id is applied. Same three
// states as Galaxy-RAGFlow's api/apps/nexus_rbac/replay_guard.py.
//
// In-process: an id forgotten by a restart is only applied again, which changes
// nothing. An empty id is always claimNew, so a pre-nonce sender keeps working.
type replayGuard struct {
	mu       sync.Mutex
	applying map[string]struct{}
	done     map[string]time.Time
}

func newReplayGuard() *replayGuard {
	return &replayGuard{applying: make(map[string]struct{}), done: make(map[string]time.Time)}
}

func (g *replayGuard) claim(id string) claimState {
	if id == "" {
		return claimNew
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for k, exp := range g.done {
		if now.After(exp) {
			delete(g.done, k)
		}
	}
	if _, ok := g.done[id]; ok {
		return claimDone
	}
	if _, ok := g.applying[id]; ok {
		return claimPending
	}
	g.applying[id] = struct{}{}
	return claimNew
}

func (g *replayGuard) finish(id string, applied bool) {
	if id == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.applying, id)
	if applied {
		g.done[id] = time.Now().Add(nexusReplayTTL)
	}
}

// IdentityEventApplier applies verified identity events to the local user
// mirror.  Satisfied by nexussync.Service (one tenant) and
// nexussync.EveryTenant (all tenants this process serves).
type IdentityEventApplier interface {
	ApplyUserChanged(ctx context.Context, evt nexussync.UserChanged) (nexussync.Outcome, error)
	// ApplyMemberLeft returns nil only when everything due is done.
	ApplyMemberLeft(ctx context.Context, evt nexussync.MemberLeft) error
}

// NexusWebhookHandler implements the ADR-040 identity-sync receiver:
// POST /v1/nexus/webhook.  Authentication is the HMAC signature — the route
// is registered outside the session-auth middleware, like the OIDC callback.
type NexusWebhookHandler struct {
	secret []byte
	sync   IdentityEventApplier
	log    *slog.Logger
	replay *replayGuard
}

// NewNexusWebhookHandler returns a NexusWebhookHandler.  secret is the shared
// webhook secret (VORTEX_WEBHOOK_SECRET, fallback NEXUS_WEBHOOK_SECRET); the
// caller must not construct the handler with an empty secret.
func NewNexusWebhookHandler(secret []byte, sync IdentityEventApplier, log *slog.Logger) *NexusWebhookHandler {
	return &NexusWebhookHandler{secret: secret, sync: sync, log: log, replay: newReplayGuard()}
}

// WithApplier replaces what events are applied to. Bootstrap calls it on the
// primary's handler once every tenant exists, before the server starts.
func (h *NexusWebhookHandler) WithApplier(sync IdentityEventApplier) {
	h.sync = sync
}

// Handle handles POST /v1/nexus/webhook (ADR-040 §3.3): it verifies the HMAC
// over the exact raw bytes, applies user.changed and tenant.member.left events,
// and acknowledges every other event type with 200 {"ignored": type} — Paca
// mirrors no groups, dataset grants, or app-admin flags, and a non-2xx would
// make identity log a delivery failure for a benign event.
func (h *NexusWebhookHandler) Handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, nexusMaxBodyBytes))
	if err != nil {
		presenter.Error(w, r, apierr.New(apierr.CodeBadRequest, "could not read request body"))
		return
	}

	if !h.verifySignature(r.Header.Get(nexusTimestampHeader), r.Header.Get(nexusSignatureHeader), body) {
		h.log.Warn("nexus webhook: rejected unverified delivery", "remote_addr", r.RemoteAddr)
		presenter.Error(w, r, apierr.New(apierr.CodeUnauthenticated, "invalid webhook signature"))
		return
	}

	var event struct {
		Type string `json:"type"`
		ID   string `json:"_id"`
	}
	if err := json.Unmarshal(body, &event); err != nil || event.Type == "" {
		presenter.Error(w, r, apierr.New(apierr.CodeBadRequest, "malformed webhook payload"))
		return
	}

	switch event.Type {
	case "user.changed":
	case "tenant.member.left":
		// Not remembered by replayGuard: applying it again changes nothing, and a
		// confirmation then always rests on the database, not on memory.
		h.handleMemberLeft(w, r, event.ID, body)
		return
	default:
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"ignored": event.Type})
		return
	}

	switch h.replay.claim(event.ID) {
	case claimDone:
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"deduped": event.ID})
		return
	case claimPending:
		// The first delivery may still fail, so this one must not be answered
		// 200: 503 makes identity's outbox send the event again later.
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "event is still being applied"})
		return
	case claimNew:
	}
	applied := false
	defer func() { h.replay.finish(event.ID, applied) }() // also on a panic
	applied = h.handleUserChanged(w, r, body)
}

// handleUserChanged applies the deprovision/restore signal (ADR-040 §3.2),
// writes the answer and reports whether the event was applied.
func (h *NexusWebhookHandler) handleUserChanged(w http.ResponseWriter, r *http.Request, body []byte) bool {
	var evt struct {
		UserID  string `json:"user_id"`
		Email   string `json:"email"`
		Status  string `json:"status"`
		Deleted bool   `json:"deleted"`
	}
	if err := json.Unmarshal(body, &evt); err != nil || evt.UserID == "" {
		presenter.Error(w, r, apierr.New(apierr.CodeBadRequest, "malformed user.changed payload"))
		return false
	}

	outcome, err := h.sync.ApplyUserChanged(r.Context(), nexussync.UserChanged{
		UserID:  evt.UserID,
		Email:   evt.Email,
		Status:  evt.Status,
		Deleted: evt.Deleted,
	})
	if err != nil {
		// Always 5xx, never a status mapped from a wrapped domain error: 5xx
		// is what makes identity's outbox retry without giving up.
		h.log.Error("nexus webhook: user.changed apply failed", "error", err, "vortex_user_id", evt.UserID)
		presenter.Error(w, r, apierr.New(apierr.CodeInternalError, "user.changed apply failed"))
		return false
	}

	switch outcome {
	case nexussync.OutcomeNotProvisioned, nexussync.OutcomeNoChange, nexussync.OutcomeConflict:
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"skipped": string(outcome)})
	default:
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"applied": string(outcome)})
	}
	return true
}

// handleMemberLeft applies tenant.member.left (SPA-19181). Identity sends the
// event until it is answered {"confirmed": "<_id>"}, so that is said only when
// everything due is done; anything else is an error status.
func (h *NexusWebhookHandler) handleMemberLeft(w http.ResponseWriter, r *http.Request, eventID string, body []byte) {
	evt, err := parseMemberLeft(body)
	if err != nil {
		presenter.Error(w, r, apierr.New(apierr.CodeBadRequest, "malformed tenant.member.left payload: "+err.Error()))
		return
	}
	if err := h.sync.ApplyMemberLeft(r.Context(), evt); err != nil {
		h.log.Error("nexus webhook: tenant.member.left apply failed", "error", err,
			"vortex_user_id", evt.UserID, "event_tenant", evt.Tenant)
		presenter.Error(w, r, apierr.New(apierr.CodeInternalError, "tenant.member.left apply failed"))
		return
	}
	answer := map[string]string{"applied": "tenant.member.left"}
	if eventID != "" {
		answer["confirmed"] = eventID
	}
	httpx.WriteJSON(w, http.StatusOK, answer)
}

func parseMemberLeft(body []byte) (nexussync.MemberLeft, error) {
	var evt struct {
		UserID string `json:"user_id"`
		Tenant string `json:"tenant"`
		LeftAt string `json:"left_at"`
	}
	if err := json.Unmarshal(body, &evt); err != nil {
		return nexussync.MemberLeft{}, errors.New("not the expected fields")
	}
	id, err := uuid.Parse(evt.UserID)
	if err != nil || len(evt.UserID) != len(id.String()) {
		return nexussync.MemberLeft{}, errors.New("user_id must be a UUID")
	}
	tenant := strings.TrimSpace(evt.Tenant)
	if tenant == "" {
		return nexussync.MemberLeft{}, errors.New("tenant is required")
	}
	leftAt, err := time.Parse(time.RFC3339, evt.LeftAt) // the layout requires a zone
	if err != nil {
		return nexussync.MemberLeft{}, errors.New("left_at must be an ISO 8601 time with a time zone")
	}
	if time.Until(leftAt) > nexusMaxClockDrift {
		// It would also end what the person is given from now until then.
		return nexussync.MemberLeft{}, errors.New("left_at is in the future")
	}
	return nexussync.MemberLeft{UserID: id.String(), Tenant: tenant, LeftAt: leftAt}, nil
}

// verifySignature checks the ADR-040 delivery signature: hex HMAC-SHA256 with
// the shared secret over "<ts>." + raw body, where ts is the unix-seconds
// value of X-Nexus-Timestamp.  Timestamps more than nexusMaxClockDrift from
// now are rejected (replay bound) and digests are compared in constant time.
func (h *NexusWebhookHandler) verifySignature(ts, sig string, body []byte) bool {
	if len(h.secret) == 0 || ts == "" || sig == "" {
		return false
	}

	tsInt, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	drift := time.Since(time.Unix(tsInt, 0))
	if drift < 0 {
		drift = -drift
	}
	if drift > nexusMaxClockDrift {
		return false
	}

	mac := hmac.New(sha256.New, h.secret)
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	expected := mac.Sum(nil)

	// Decode the presented hex digest to bytes so the comparison is
	// case-insensitive and length mismatches fail closed.
	got, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	return hmac.Equal(expected, got)
}
