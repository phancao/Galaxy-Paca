package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	userdom "github.com/Paca-AI/api/internal/domain/user"
	jwttoken "github.com/Paca-AI/api/internal/platform/token"
	authsvc "github.com/Paca-AI/api/internal/service/auth"
)

// SPA-19262: a session counts from before its password was read, and both of its
// tokens say so, also after a refresh. Otherwise someone who signs in with the
// old password while it is being replaced would outlast the ending.
func TestLogin_SessionCountsFromBeforeThePasswordWasRead(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("password-1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	u := &userdom.User{ID: uuid.New(), Username: "alice", PasswordHash: string(hash)}
	var read time.Time
	repo := &stubUserRepo{
		findByUsername: func(context.Context, string) (*userdom.User, error) {
			read = time.Now()
			// Tokens carry whole seconds, so go on in the next one.
			time.Sleep(time.Until(read.Truncate(time.Second).Add(time.Second)))
			return u, nil
		},
		findByID: func(context.Context, uuid.UUID) (*userdom.User, error) { return u, nil },
	}
	tm := jwttoken.New("test-secret", time.Minute, time.Hour)
	svc := authsvc.New(repo, tm, &stubRefreshStore{}, time.Hour, time.Hour)

	pair, err := svc.Login(t.Context(), "alice", "password-1", false)
	if err != nil {
		t.Fatal(err)
	}
	next, err := svc.Refresh(t.Context(), pair.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{
		"access": pair.AccessToken, "refresh": pair.RefreshToken,
		"refreshed access": next.AccessToken, "refreshed refresh": next.RefreshToken,
	} {
		claims, err := tm.Verify(token)
		if err != nil {
			t.Fatal(err)
		}
		if claims.SignedInAt == nil || claims.SignedInAt.Unix() > read.Unix() {
			t.Errorf("%s token: session began %v, the password was read %v", name, claims.SignedInAt, read)
		}
	}
}
