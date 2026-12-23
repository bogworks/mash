package listset

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
)

// The calculation used for a token over the cap gives the size of a real token just under it (#2578).
func TestOverCapSizeMatchesTheRealEncoding(t *testing.T) {
	op, claims, _, err := newAccountClaims()
	if err != nil {
		t.Fatal(err)
	}
	claims.Description = strings.Repeat("d", 700_000)
	tok, err := SignAccount(claims, op)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.IndexByte(tok, '.') + 1 + base64.RawURLEncoding.EncodedLen(len(payload)) + 1 + ed25519SigChars; got != len(tok) {
		t.Fatalf("calculated %d, encoded %d", got, len(tok))
	}
	under := len(tok)

	// The same claims with more bytes than the cap allows: the size grows by exactly what was added, in base64.
	const more = 300_000
	claims.Description += strings.Repeat("d", more)
	_, err = SignAccount(claims, op)
	var over *OverCapError
	if !errors.As(err, &over) || !errors.Is(err, jwt.ErrTokenTooLarge) {
		t.Fatalf("over the cap: %v", err)
	}
	if d := over.Bytes - under - more*4/3; d < -2 || d > 2 || over.Bytes <= jwt.MaxTokenSize {
		t.Errorf("size %d after %d, added %d", over.Bytes, under, more)
	}
	if !strings.Contains(err.Error(), "token size") {
		t.Errorf("the library's words are lost: %v", err)
	}
}
