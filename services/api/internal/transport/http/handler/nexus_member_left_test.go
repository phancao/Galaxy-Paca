package handler_test

// SPA-19181: identity stops sending tenant.member.left once it is answered
// {"confirmed": "<_id>"}, so that is said only when everything due is done.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	userdom "github.com/Paca-AI/api/internal/domain/user"
	"github.com/Paca-AI/api/internal/service/nexussync"
	"github.com/Paca-AI/api/internal/transport/http/handler"
)

// leaveRecorder records tenant.member.left events and answers each with fail.
type leaveRecorder struct {
	applierFunc
	got  []nexussync.MemberLeft
	fail error
}

func (r *leaveRecorder) ApplyMemberLeft(_ context.Context, evt nexussync.MemberLeft) error {
	r.got = append(r.got, evt)
	return r.fail
}

func newLeaveHandler() (*handler.NexusWebhookHandler, *leaveRecorder) {
	rec := &leaveRecorder{}
	return handler.NewNexusWebhookHandler([]byte(nexusTestSecret), rec, slog.New(slog.DiscardHandler)), rec
}

const leaver = "9aff86cd-4f98-5a42-97bd-6e6b0f71a672"

func leftBody(id, userID, tenant, leftAt string) string {
	return fmt.Sprintf(`{"type":"tenant.member.left","_id":%q,"user_id":%q,"tenant":%q,"left_at":%q,"confirm":true}`, id, userID, tenant, leftAt)
}

func confirmed(t *testing.T, body string) (string, bool) {
	t.Helper()
	var answer map[string]any
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	id, ok := answer["confirmed"].(string)
	return id, ok
}

func TestMemberLeft_ConfirmedEachTimeItIsApplied(t *testing.T) {
	h, rec := newLeaveHandler()
	body := leftBody("evt-7", strings.ToUpper(leaver), " beta ", "2027-01-01T10:00:00.123456+07:00")
	for range 2 {
		res := deliverNexus(h, body)
		if id, _ := confirmed(t, res.Body.String()); res.Code != http.StatusOK || id != "evt-7" {
			t.Fatalf("%d %s", res.Code, res.Body)
		}
	}
	want := nexussync.MemberLeft{UserID: leaver, Tenant: "beta", LeftAt: time.Date(2027, 1, 1, 3, 0, 0, 123456000, time.UTC)}
	if len(rec.got) != 2 {
		t.Fatalf("applied %d times, want 2: a confirmation rests on the database", len(rec.got))
	}
	for _, got := range rec.got {
		if got.UserID != want.UserID || got.Tenant != want.Tenant || !got.LeftAt.Equal(want.LeftAt) {
			t.Errorf("applied %+v, want %+v", got, want)
		}
	}
}

func TestMemberLeft_AnIDSeenInAnotherEventConfirmsNothing(t *testing.T) {
	h, rec := newLeaveHandler()
	rec.applierFunc = func(context.Context, nexussync.UserChanged) (nexussync.Outcome, error) {
		return nexussync.OutcomeNoChange, nil
	}
	wantAnswer(t, deliverNexus(h, `{"type":"user.changed","_id":"evt-1","user_id":"sub-1","status":"active"}`), http.StatusOK, "no change")
	rec.fail = errors.New("database down")
	wantAnswer(t, deliverNexus(h, leftBody("evt-1", leaver, "beta", "2027-01-01T10:00:00Z")), http.StatusInternalServerError, "")
}

func TestMemberLeft_FailureIsNeverConfirmed(t *testing.T) {
	// The second one would be a 404 if its own status were used.
	for _, failure := range []error{errors.New("database down"), fmt.Errorf("apply: %w", userdom.ErrNotFound)} {
		h, rec := newLeaveHandler()
		rec.fail = failure
		res := deliverNexus(h, leftBody("evt-7", leaver, "beta", "2027-01-01T10:00:00Z"))
		if _, ok := confirmed(t, res.Body.String()); res.Code != http.StatusInternalServerError || ok {
			t.Errorf("%v: %d %s", failure, res.Code, res.Body)
		}
	}
}

func TestMemberLeft_WithoutAnIDIsAppliedAndNotConfirmed(t *testing.T) {
	h, rec := newLeaveHandler()
	res := deliverNexus(h, leftBody("", leaver, "beta", "2027-01-01T10:00:00Z"))
	if _, ok := confirmed(t, res.Body.String()); res.Code != http.StatusOK || ok || len(rec.got) != 1 {
		t.Errorf("%d %s, applied %d times", res.Code, res.Body, len(rec.got))
	}
}

func TestMemberLeft_ABadPayloadChangesNothing(t *testing.T) {
	const at = "2027-01-01T10:00:00Z"
	for name, body := range map[string]string{
		"no user":              leftBody("e", "", "beta", at),
		"user is no uuid":      leftBody("e", "person-1", "beta", at),
		"user in another form": leftBody("e", "urn:uuid:"+leaver, "beta", at),
		"no tenant":            leftBody("e", leaver, " ", at),
		"no time":              leftBody("e", leaver, "beta", ""),
		"time without a zone":  leftBody("e", leaver, "beta", "2027-01-01T10:00:00"),
		"time in the future":   leftBody("e", leaver, "beta", time.Now().Add(time.Hour).Format(time.RFC3339)),
		"wrong types":          `{"type":"tenant.member.left","_id":"e","user_id":7,"tenant":"beta","left_at":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, rec := newLeaveHandler()
			wantAnswer(t, deliverNexus(h, body), http.StatusBadRequest, "")
			if len(rec.got) != 0 {
				t.Error("applied")
			}
		})
	}
}
