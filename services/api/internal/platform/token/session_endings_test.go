package jwttoken_test

import (
	"context"
	"errors"
	"testing"
	"time"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
)

type endingsStub struct {
	at  map[string]time.Time
	err error
}

func (s endingsStub) SessionsEndedAt(_ context.Context, subject string) (time.Time, error) {
	return s.at[subject], s.err
}

// SPA-19262: a token is refused if its session began before the sessions of its
// account were ended, however recently the token itself was issued.
func TestAdmit_RefusesEndedSessions(t *testing.T) {
	now := time.Now()
	plain := jwttoken.New("secret", time.Hour, time.Hour)
	since := func(ago time.Duration) string {
		tok, err := plain.IssueAccessSince(now.Add(-ago), "ended", "alice", "USER", "fam", false)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	refresh, err := plain.IssueRefreshSince(now.Add(-time.Hour), "ended", "alice", "USER", "fam", true, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	undated, err := plain.IssueAccess("ended", "alice", "USER", "fam", false)
	if err != nil {
		t.Fatal(err)
	}
	other, err := plain.IssueAccessSince(now.Add(-time.Hour), "other", "bob", "USER", "fam", false)
	if err != nil {
		t.Fatal(err)
	}

	at := func(ended time.Time) endingsStub { return endingsStub{at: map[string]time.Time{"ended": ended}} }
	minuteAgo := at(now.Add(-time.Minute))
	down := errors.New("redis is down")
	for _, c := range []struct {
		name    string
		endings jwttoken.SessionEndings
		token   string
		want    error
	}{
		{"began before", minuteAgo, since(time.Hour), domainauth.ErrSessionInvalidated},
		{"refresh token, began before", minuteAgo, refresh, domainauth.ErrSessionInvalidated},
		{"began in the same second", minuteAgo, since(time.Minute), domainauth.ErrSessionInvalidated},
		{"began after", minuteAgo, since(time.Second), nil},
		{"undated, issued before", at(now.Add(time.Minute)), undated, domainauth.ErrSessionInvalidated},
		{"undated, issued after", minuteAgo, undated, nil},
		{"another account", minuteAgo, other, nil},
		{"never ended", endingsStub{}, since(time.Hour), nil},
		{"not known", endingsStub{err: down}, since(time.Second), down},
		{"no token", minuteAgo, "not.a.token", domainauth.ErrTokenInvalid},
	} {
		claims, err := plain.WithSessionEndings(c.endings).Admit(t.Context(), c.token)
		if !errors.Is(err, c.want) || (err == nil) != (claims != nil) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}
