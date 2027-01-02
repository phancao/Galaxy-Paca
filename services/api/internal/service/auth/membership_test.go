package auth_test

// SPA-18987: a refresh asks whether the person is still a member, and a session
// has an end however often it is refreshed.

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

type membershipAnswer struct{ err error }

func (m *membershipAnswer) Check(context.Context, *userdom.User) error { return m.err }

// usedTokens is the refresh store's rule: the first use is free, and later ones
// learn when it was. Ages let a test pretend time has passed.
type usedTokens struct {
	stubRefreshStore
	first   map[string]time.Time
	age     time.Duration
	revoked bool
}

func (s *usedTokens) RecordFirstUse(_ context.Context, jti string, _ time.Duration) (*time.Time, error) {
	if at, ok := s.first[jti]; ok {
		at = at.Add(-s.age)
		return &at, nil
	}
	s.first[jti] = time.Now()
	return nil, nil
}

func (s *usedTokens) RevokeFamily(context.Context, string, time.Duration) error {
	s.revoked = true
	return nil
}

func memberSession(t *testing.T, readErr *error) (*authsvc.Service, *jwttoken.Manager, *usedTokens, *membershipAnswer, string) {
	t.Helper()
	u := &userdom.User{ID: uuid.New(), Username: "alice", OIDCSub: "sub-1"}
	repo := &stubUserRepo{findByID: func(context.Context, uuid.UUID) (*userdom.User, error) {
		if readErr != nil && *readErr != nil {
			return nil, *readErr
		}
		return u, nil
	}}
	tm := jwttoken.New("test-secret", 15*time.Minute, 7*24*time.Hour)
	store := &usedTokens{first: map[string]time.Time{}}
	answer := &membershipAnswer{}
	svc := authsvc.New(repo, tm, store, 7*24*time.Hour, 24*time.Hour).
		WithMembership(answer).WithSessionMaxTTL(30 * 24 * time.Hour)
	pair, err := svc.IssueSession(context.Background(), u, true)
	if err != nil {
		t.Fatalf("issue session: %v", err)
	}
	return svc, tm, store, answer, pair.RefreshToken
}

// The retry after an outage uses the very same cookie. It must work whether it
// comes at once or much later than the reuse grace period.
func TestRefresh_AnOutageDoesNotCostTheSession(t *testing.T) {
	ctx := context.Background()
	var readErr error
	svc, _, store, answer, token := memberSession(t, &readErr)
	store.age = time.Hour // any recorded use would now look like a stolen token

	answer.err = domainauth.ErrMembershipUnavailable
	for range 3 {
		if _, err := svc.Refresh(ctx, token); !errors.Is(err, domainauth.ErrMembershipUnavailable) {
			t.Fatalf("identity down: %v", err)
		}
	}
	answer.err, readErr = nil, errors.New("database down")
	if _, err := svc.Refresh(ctx, token); err == nil || errors.Is(err, domainauth.ErrSessionInvalidated) {
		t.Fatalf("an unreadable account ended the session: %v", err)
	}
	readErr = nil
	if _, err := svc.Refresh(ctx, token); err != nil || store.revoked {
		t.Fatalf("after the outage: %v, family revoked %v", err, store.revoked)
	}
	// Reuse detection still works once the token was really used.
	if _, err := svc.Refresh(ctx, token); !errors.Is(err, domainauth.ErrSessionInvalidated) || !store.revoked {
		t.Fatalf("reuse: %v, family revoked %v", err, store.revoked)
	}
}

func TestRefresh_SomeoneWhoLeftIsSignedOutAtOnce(t *testing.T) {
	svc, _, store, answer, token := memberSession(t, nil)
	answer.err = domainauth.ErrNotMember
	if _, err := svc.Refresh(context.Background(), token); !errors.Is(err, domainauth.ErrSessionInvalidated) {
		t.Fatalf("got %v", err)
	}
	// Presenting it again still counts as reuse, member or not.
	store.age = time.Hour
	if _, err := svc.Refresh(context.Background(), token); !errors.Is(err, domainauth.ErrSessionInvalidated) || !store.revoked {
		t.Fatalf("reuse: %v, family revoked %v", err, store.revoked)
	}
}

func TestRefresh_ASessionEndsCountedFromSignIn(t *testing.T) {
	ctx := context.Background()
	svc, tm, _, _, _ := memberSession(t, nil)
	const week, limit = 7 * 24 * time.Hour, 30 * 24 * time.Hour
	signedIn := func(ago time.Duration) string {
		t.Helper()
		token, err := tm.IssueRefreshSince(time.Now().Add(-ago), uuid.NewString(), "alice", "USER", "fam", true, week)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}

	if _, err := svc.Refresh(ctx, signedIn(limit+time.Minute)); !errors.Is(err, domainauth.ErrSessionInvalidated) {
		t.Errorf("past the limit: %v", err)
	}

	// Near the end the token and its cookie are cut to what is left, and the
	// sign-in time survives the rotation.
	pair, err := svc.Refresh(ctx, signedIn(limit-time.Hour))
	if err != nil {
		t.Fatalf("near the limit: %v", err)
	}
	claims, err := tm.Verify(pair.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(claims.ExpiresAt.Time); left > time.Hour || pair.RefreshTTL > time.Hour {
		t.Errorf("token lives %v, cookie %v; one hour was left", left, pair.RefreshTTL)
	}
	if age := time.Since(claims.SignedInAt.Time); age < limit-time.Hour-time.Minute {
		t.Errorf("the sign-in time moved: session now looks %v old", age)
	}
}

// Tokens issued before the sign-in time was recorded keep working, and get one.
func TestRefresh_AnOlderTokenCountsFromItsOwnIssue(t *testing.T) {
	svc, tm, _, _, _ := memberSession(t, nil)
	old, err := tm.IssueRefreshWithTTL(uuid.NewString(), "alice", "USER", "fam", true, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	before, err := tm.Verify(old)
	if err != nil || before.SignedInAt != nil {
		t.Fatalf("not an old token: %v %v", before.SignedInAt, err)
	}
	pair, err := svc.Refresh(context.Background(), old)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	after, err := tm.Verify(pair.RefreshToken)
	if err != nil || after.SignedInAt == nil || !after.SignedInAt.Equal(before.IssuedAt.Time) {
		t.Fatalf("sign-in time %v, want %v (%v)", after.SignedInAt, before.IssuedAt, err)
	}
}

// A password is a way in like any other.
func TestLogin_APasswordNeedsTheMembershipToo(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("password-1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	repo := &stubUserRepo{findByUsername: func(context.Context, string) (*userdom.User, error) {
		return &userdom.User{ID: uuid.New(), Username: "alice", PasswordHash: string(hash)}, nil
	}}
	answer := &membershipAnswer{}
	svc := authsvc.New(repo, jwttoken.New("test-secret", time.Minute, time.Hour), &usedTokens{}, time.Hour, time.Hour).
		WithMembership(answer)
	for _, want := range []error{nil, domainauth.ErrNotMember, domainauth.ErrMembershipUnavailable} {
		answer.err = want
		pair, err := svc.Login(context.Background(), "alice", "password-1", false)
		if !errors.Is(err, want) || (want != nil && pair != nil) {
			t.Errorf("got %v, want %v", err, want)
		}
		// Who is a member is not for somebody without the password.
		if _, err := svc.Login(context.Background(), "alice", "wrong", false); !errors.Is(err, domainauth.ErrInvalidCredentials) {
			t.Errorf("wrong password: %v", err)
		}
	}
}

// SPA-19181: leaving a company ends the sessions begun before that moment, to
// the microsecond, and none begun at it or later.
func TestRefresh_EndsSessionsBegunBeforeTheRevocation(t *testing.T) {
	ctx := context.Background()
	revokedAt := time.Now().Add(-time.Hour).Truncate(time.Second).Add(500 * time.Millisecond)
	u := &userdom.User{ID: uuid.New(), Username: "alice", Role: "USER", SessionsRevokedBefore: &revokedAt}
	repo := &stubUserRepo{findByID: func(context.Context, uuid.UUID) (*userdom.User, error) { return u, nil }}
	tm := jwttoken.New("test-secret", 15*time.Minute, 7*24*time.Hour)
	svc := authsvc.New(repo, tm, &usedTokens{first: map[string]time.Time{}}, 7*24*time.Hour, 24*time.Hour)

	for _, c := range []struct {
		name  string
		begun time.Time
		over  bool
	}{
		{"a microsecond before", revokedAt.Add(-time.Microsecond), true},
		{"at that moment", revokedAt, false},
		{"a microsecond after", revokedAt.Add(time.Microsecond), false},
	} {
		token, err := tm.IssueRefreshSince(c.begun, u.ID.String(), "alice", "ADMIN", "fam", true, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := svc.Refresh(ctx, token)
		if over := errors.Is(err, domainauth.ErrSessionInvalidated); over != c.over || (err != nil && !over) {
			t.Fatalf("%s: err %v, want the session over: %v", c.name, err, c.over)
		}
		if err != nil {
			continue
		}
		// The rotated token still says when the session began, and the role is the
		// account's now.
		claims, err := tm.Verify(pair.RefreshToken)
		if err != nil || claims.SignedInAt == nil || !claims.SignedInAt.Equal(c.begun) || claims.Role != "USER" {
			t.Errorf("%s: rotated token %+v, err %v", c.name, claims, err)
		}
	}
}
