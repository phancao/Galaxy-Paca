package handler_test

// SPA-18269: an identity event counts as handled only after it was applied. The
// receiver used to record the event id first, so identity's retry after a failed
// apply was answered 200 "deduped" and the disabled user kept their account.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/service/nexussync"
	"github.com/Paca-AI/api/internal/transport/http/handler"
)

const nexusTestSecret = "nexus-test-secret"

type applierFunc func(ctx context.Context, evt nexussync.UserChanged) (nexussync.Outcome, error)

func (f applierFunc) ApplyUserChanged(ctx context.Context, evt nexussync.UserChanged) (nexussync.Outcome, error) {
	return f(ctx, evt)
}

func (applierFunc) ApplyMemberLeft(context.Context, nexussync.MemberLeft) error {
	return errors.New("not a user.changed event")
}

func newNexusHandler(apply applierFunc) *handler.NexusWebhookHandler {
	return handler.NewNexusWebhookHandler([]byte(nexusTestSecret), apply,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func deliverNexus(h *handler.NexusWebhookHandler, body string) *httptest.ResponseRecorder {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(nexusTestSecret))
	mac.Write([]byte(ts + "." + body))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/nexus/webhook", strings.NewReader(body))
	req.Header.Set("X-Nexus-Timestamp", ts)
	req.Header.Set("X-Nexus-Signature", hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	h.Handle(rec, req)
	return rec
}

const disabledEvent = `{"type":"user.changed","_id":"evt-1","user_id":"sub-1","status":"suspended"}`

func wantAnswer(t *testing.T, rec *httptest.ResponseRecorder, status int, part string) {
	t.Helper()
	if rec.Code != status || !strings.Contains(rec.Body.String(), part) {
		t.Fatalf("got %d %s, want %d containing %q", rec.Code, rec.Body.String(), status, part)
	}
}

func TestNexusWebhook_RedeliveryAfterFailedApplyIsApplied(t *testing.T) {
	failures := map[string]error{
		"database error": errors.New("database went away"),
		// presenter.Error maps this one to 404; the outbox gives up on a 4xx.
		"wrapped domain error": fmt.Errorf("apply: %w", userdom.ErrNotFound),
	}
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			calls := 0
			h := newNexusHandler(func(context.Context, nexussync.UserChanged) (nexussync.Outcome, error) {
				calls++
				if calls == 1 {
					return "", failure
				}
				return nexussync.OutcomeDeprovisioned, nil
			})
			wantAnswer(t, deliverNexus(h, disabledEvent), http.StatusInternalServerError, "")
			wantAnswer(t, deliverNexus(h, disabledEvent), http.StatusOK, `"applied":"deprovisioned"`)
			if calls != 2 {
				t.Fatalf("applied %d times, want 2", calls)
			}
		})
	}
}

func TestNexusWebhook_RedeliveryAfterPanicIsApplied(t *testing.T) {
	calls := 0
	h := newNexusHandler(func(context.Context, nexussync.UserChanged) (nexussync.Outcome, error) {
		calls++
		if calls == 1 {
			panic("boom")
		}
		return nexussync.OutcomeDeprovisioned, nil
	})
	func() {
		defer func() { _ = recover() }()
		deliverNexus(h, disabledEvent)
	}()
	wantAnswer(t, deliverNexus(h, disabledEvent), http.StatusOK, `"applied":"deprovisioned"`)
}

func TestNexusWebhook_RedeliveryAfterSuccessIsNotAppliedTwice(t *testing.T) {
	calls := 0
	h := newNexusHandler(func(context.Context, nexussync.UserChanged) (nexussync.Outcome, error) {
		calls++
		return nexussync.OutcomeDeprovisioned, nil
	})
	wantAnswer(t, deliverNexus(h, disabledEvent), http.StatusOK, `"applied":"deprovisioned"`)
	wantAnswer(t, deliverNexus(h, disabledEvent), http.StatusOK, `"deduped":"evt-1"`)
	if calls != 1 {
		t.Fatalf("applied %d times, want 1", calls)
	}
}

func TestNexusWebhook_TwoDeliveriesAtOnceApplyOnce(t *testing.T) {
	var calls atomic.Int32
	applying, finish := make(chan struct{}), make(chan struct{})
	h := newNexusHandler(func(context.Context, nexussync.UserChanged) (nexussync.Outcome, error) {
		if calls.Add(1) == 1 {
			close(applying)
			<-finish
		}
		return nexussync.OutcomeDeprovisioned, nil
	})
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- deliverNexus(h, disabledEvent) }()
	<-applying

	// Not 200: the first delivery may still fail.
	second := deliverNexus(h, disabledEvent)
	close(finish)
	wantAnswer(t, second, http.StatusServiceUnavailable, "still being applied")
	wantAnswer(t, <-first, http.StatusOK, `"applied":"deprovisioned"`)
	wantAnswer(t, deliverNexus(h, disabledEvent), http.StatusOK, `"deduped":"evt-1"`)
	if n := calls.Load(); n != 1 {
		t.Fatalf("applied %d times, want 1", n)
	}
}

func TestNexusWebhook_EventWithoutIDIsAlwaysApplied(t *testing.T) {
	calls := 0
	h := newNexusHandler(func(context.Context, nexussync.UserChanged) (nexussync.Outcome, error) {
		calls++
		return nexussync.OutcomeNoChange, nil
	})
	body := `{"type":"user.changed","user_id":"sub-1","status":"suspended"}`
	wantAnswer(t, deliverNexus(h, body), http.StatusOK, "no change")
	wantAnswer(t, deliverNexus(h, body), http.StatusOK, "no change")
	if calls != 2 {
		t.Fatalf("applied %d times, want 2", calls)
	}
}
