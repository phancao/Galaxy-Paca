package jwttoken_test

import (
	"context"
	"errors"
	"testing"
	"time"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
)

type versionsStub struct {
	of  map[string]int64
	err error
}

func (s versionsStub) PasswordVersion(_ context.Context, subject string) (int64, error) {
	return s.of[subject], s.err
}

// SPA-19262: a session begun with a password lasts as long as that password.
func TestAdmit_SessionsLastAsLongAsTheirPassword(t *testing.T) {
	plain := jwttoken.New("secret", time.Hour, time.Hour)
	at := func(version int64) domainauth.SessionOrigin {
		return domainauth.SessionOrigin{SignedInAt: time.Now(), PasswordVersion: version}
	}
	vortex := domainauth.SessionOrigin{SignedInAt: time.Now(), WithVortex: true}
	versions := versionsStub{of: map[string]int64{"replaced": 2}}
	down := versionsStub{err: errors.New("the database is down")}

	for _, c := range []struct {
		name     string
		versions jwttoken.PasswordVersions
		subject  string
		origin   domainauth.SessionOrigin
		want     error
	}{
		{"current password", versions, "replaced", at(2), nil},
		{"replaced password", versions, "replaced", at(1), domainauth.ErrSessionInvalidated},
		{"no version in the token", versions, "replaced", domainauth.SessionOrigin{}, domainauth.ErrSessionInvalidated},
		{"no version, never replaced", versions, "other", domainauth.SessionOrigin{}, nil},
		{"Vortex session", versions, "replaced", vortex, nil},
		{"cannot be checked", down, "other", at(0), domainauth.ErrSessionCheckUnavailable},
	} {
		access, err := plain.IssueAccessSince(c.origin, c.subject, "alice", "USER", "fam", false)
		if err != nil {
			t.Fatal(err)
		}
		refresh, err := plain.IssueRefreshSince(c.origin, c.subject, "alice", "USER", "fam", true, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		for kind, token := range map[string]string{"access": access, "refresh": refresh} {
			claims, err := plain.WithPasswordVersions(c.versions).Admit(t.Context(), token)
			if !errors.Is(err, c.want) || (err == nil) != (claims != nil) {
				t.Errorf("%s, %s token: %v, want %v", c.name, kind, err, c.want)
			}
		}
	}
	if _, err := plain.WithPasswordVersions(versions).Admit(t.Context(), "not.a.token"); !errors.Is(err, domainauth.ErrTokenInvalid) {
		t.Errorf("no token: %v", err)
	}
}
