package redis

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const sessionsEndedPrefix = "sessions:ended:"

// SessionEndings records when all sessions of an account were ended. It lives
// in the tenant's own Redis, next to the revoked token families.
type SessionEndings struct {
	client *redis.Client
}

// NewSessionEndings returns a SessionEndings backed by the given Redis client.
func NewSessionEndings(client *redis.Client) *SessionEndings {
	return &SessionEndings{client: client}
}

// EndSessions ends every session of the account that began up to at. ttl must
// be at least the life of the longest-lived token.
func (s *SessionEndings) EndSessions(ctx context.Context, subject string, at time.Time, ttl time.Duration) error {
	if err := s.client.Set(ctx, sessionsEndedPrefix+subject, at.Unix(), ttl).Err(); err != nil {
		return fmt.Errorf("session endings: record: %w", err)
	}
	return nil
}

// SessionsEndedAt returns when the sessions of the account were ended, or the
// zero time.
func (s *SessionEndings) SessionsEndedAt(ctx context.Context, subject string) (time.Time, error) {
	at, err := s.client.Get(ctx, sessionsEndedPrefix+subject).Int64()
	if errors.Is(err, redis.Nil) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("session endings: read: %w", err)
	}
	return time.Unix(at, 0), nil
}
