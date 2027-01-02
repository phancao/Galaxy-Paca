package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	domainauth "github.com/Paca-AI/api/internal/domain/auth"
	userdom "github.com/Paca-AI/api/internal/domain/user"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
	authsvc "github.com/Paca-AI/api/internal/service/auth"
)

// SPA-19262: both tokens say what the session began with, also after a refresh.
func TestSession_TokensCarryTheirOrigin(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("password-1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	u := &userdom.User{ID: uuid.New(), Username: "alice", PasswordHash: string(hash), PasswordVersion: 7}
	repo := &stubUserRepo{
		findByUsername: func(context.Context, string) (*userdom.User, error) { return u, nil },
		findByID: func(context.Context, uuid.UUID) (*userdom.User, error) {
			later := *u
			later.PasswordVersion = 8 // a refresh must not adopt it
			return &later, nil
		},
	}
	tm := jwttoken.New("test-secret", time.Minute, time.Hour)
	svc := authsvc.New(repo, tm, &stubRefreshStore{}, time.Hour, time.Hour)

	for name, c := range map[string]struct {
		begin   func() (*domainauth.TokenPair, error)
		version int64
		vortex  bool
	}{
		"password": {func() (*domainauth.TokenPair, error) { return svc.Login(t.Context(), "alice", "password-1", false) }, 7, false},
		"Vortex":   {func() (*domainauth.TokenPair, error) { return svc.IssueSession(t.Context(), u, false) }, 0, true},
	} {
		pair, err := c.begin()
		if err != nil {
			t.Fatal(err)
		}
		next, err := svc.Refresh(t.Context(), pair.RefreshToken)
		if err != nil {
			t.Fatal(err)
		}
		for which, token := range map[string]string{
			"access": pair.AccessToken, "refresh": pair.RefreshToken,
			"refreshed access": next.AccessToken, "refreshed refresh": next.RefreshToken,
		} {
			claims, err := tm.Verify(token)
			if err != nil {
				t.Fatal(err)
			}
			if claims.PasswordVersion != c.version || claims.WithVortex != c.vortex {
				t.Errorf("%s session, %s token: version %d, Vortex %v", name, which, claims.PasswordVersion, claims.WithVortex)
			}
		}
	}
}
