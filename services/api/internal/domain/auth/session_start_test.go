package auth

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestSessionStart_KeepsMicrosecondsAndReadsOlderTokens(t *testing.T) {
	want := time.UnixMicro(1798874721_000045)
	b, err := json.Marshal(Claims{SignedInAt: &SessionStart{Time: want}})
	if err != nil {
		t.Fatal(err)
	}
	var back Claims
	if err := json.Unmarshal(b, &back); err != nil || !back.SignedInAt.Equal(want) {
		t.Fatalf("%s read back as %v, err %v", b, back.SignedInAt, err)
	}

	// The release before this one reads the field as a jwt.NumericDate.
	var older struct {
		SignedInAt *jwt.NumericDate `json:"sia"`
	}
	if err := json.Unmarshal(b, &older); err != nil || older.SignedInAt.Unix() != want.Unix() {
		t.Fatalf("older release reads %v, err %v", older.SignedInAt, err)
	}
	for in, want := range map[string]time.Time{
		"1798874721":     time.Unix(1798874721, 0),
		"1798874721.5":   time.UnixMicro(1798874721_500000),
		"1798874721.045": time.UnixMicro(1798874721_045000),
	} {
		var got SessionStart
		if err := json.Unmarshal([]byte(in), &got); err != nil || !got.Equal(want) {
			t.Errorf("%s read as %v, err %v", in, got, err)
		}
	}
	for _, in := range []string{`"soon"`, `1e9`, `1.x`} {
		if err := new(SessionStart).UnmarshalJSON([]byte(in)); err == nil {
			t.Errorf("%s was accepted", in)
		}
	}
	if err := json.Unmarshal([]byte(`{"sia":null}`), &back); err != nil || back.SignedInAt != nil {
		t.Errorf("null: %v, err %v", back.SignedInAt, err)
	}
}
