package auth_test

// SPA-19168: whoever signs in with Vortex does not sign in with a password, and
// the refusal does not tell which accounts those are.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
	authsvc "github.com/Paca-AI/api/internal/service/auth"
)

type countedMembership struct{ asked int }

func (m *countedMembership) Check(context.Context, *userdom.User) error {
	m.asked++
	return nil
}

func TestLogin_RefusalsLookAlike(t *testing.T) {
	const right = "password-1"
	b, err := bcrypt.GenerateFromPassword([]byte(right), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}
	accounts := map[string]*userdom.User{
		"ordinary":             {ID: uuid.New(), PasswordHash: string(b)},
		"linked":               {ID: uuid.New(), PasswordHash: userdom.NoPassword, OIDCSub: uuid.NewString()},
		"linked with a hash":   {ID: uuid.New(), PasswordHash: string(b), OIDCSub: uuid.NewString()},
		"linked to no uuid":    {ID: uuid.New(), PasswordHash: string(b), OIDCSub: "some-subject"},
		"linked service":       {ID: uuid.New(), PasswordHash: string(b), OIDCSub: uuid.NewString(), IsService: true},
		"without any password": {ID: uuid.New(), PasswordHash: userdom.NoPassword},
	}
	repo := &stubUserRepo{findByUsername: func(_ context.Context, name string) (*userdom.User, error) {
		if u := accounts[name]; u != nil {
			return u, nil
		}
		return nil, userdom.ErrNotFound
	}}
	membership := &countedMembership{}
	svc := authsvc.New(repo, jwttoken.New("test-secret", time.Minute, time.Hour), &stubRefreshStore{}, time.Hour, time.Hour).
		WithMembership(membership)

	if _, err := svc.Login(t.Context(), "ordinary", right, false); err != nil {
		t.Fatalf("the ordinary account: %v", err)
	}
	membership.asked = 0

	refuse := func(name, password string) time.Duration {
		t.Helper()
		start := time.Now()
		pair, err := svc.Login(t.Context(), name, password, false)
		took := time.Since(start)
		if pair != nil || !errors.Is(err, domainauth.ErrInvalidCredentials) {
			t.Fatalf("%s: %v", name, err)
		}
		return took
	}

	// The shortest of several runs is the work itself, without what else the
	// machine was doing, so more runs only bring the numbers closer.
	shortest := map[string]time.Duration{}
	run := func(name, password string) {
		if d := refuse(name, password); shortest[name] == 0 || d < shortest[name] {
			shortest[name] = d
		}
	}
	alike := func(name string) bool {
		got, want := shortest[name], shortest["ordinary"]
		return got > want/2 && got < want*3/2
	}
	for _, name := range []string{"linked", "linked with a hash", "linked to no uuid", "linked service", "without any password", "unknown"} {
		for range 8 {
			run("ordinary", "wrong-password")
			run(name, right)
			if alike(name) {
				break
			}
		}
		if !alike(name) {
			t.Errorf("%s: refused in %v, a wrong password in %v", name, shortest[name], shortest["ordinary"])
		}
	}
	if membership.asked != 0 {
		t.Errorf("identity was asked %d times about somebody who was refused", membership.asked)
	}
}
