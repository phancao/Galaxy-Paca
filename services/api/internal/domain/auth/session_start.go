package auth

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SessionStart is a moment in a token, in seconds since 1970 like every JWT date
// but with microseconds. jwt.NumericDate keeps whole seconds, which cannot tell
// a session begun just before a person left from one begun just after
// (SPA-19181). It reads the whole seconds of older tokens, and older releases
// read it.
type SessionStart struct{ time.Time }

// MarshalJSON writes the moment as a JSON number.
func (s SessionStart) MarshalJSON() ([]byte, error) {
	us := s.UnixMicro()
	return fmt.Appendf(nil, "%d.%06d", us/1e6, us%1e6), nil
}

// UnmarshalJSON reads a JSON number of seconds.
func (s *SessionStart) UnmarshalJSON(b []byte) error {
	whole, fraction, _ := strings.Cut(string(b), ".")
	sec, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return fmt.Errorf("auth: session start %q: %w", b, err)
	}
	us, err := strconv.ParseInt((fraction + "000000")[:6], 10, 64)
	if err != nil {
		return fmt.Errorf("auth: session start %q: %w", b, err)
	}
	s.Time = time.UnixMicro(sec*1e6 + us)
	return nil
}
