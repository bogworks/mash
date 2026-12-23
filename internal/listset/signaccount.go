package listset

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// OverCapError is an account JWT the library refused to encode because it is over jwt.MaxTokenSize.
type OverCapError struct {
	// Bytes is the size the token would have had; Keys and Revocations are the entries it would have carried.
	Bytes, Keys, Revocations int
	err                      error
}

func (e *OverCapError) Error() string { return e.err.Error() }

func (e *OverCapError) Unwrap() error { return e.err }

// ed25519SigChars is the unpadded base64 length of an ed25519 signature, the last part of a token.
const ed25519SigChars = 86

// SignAccount is ac.Encode(kp), with the refusal of a token over the library's cap returned as an *OverCapError that
// carries its size.
func SignAccount(ac *jwt.AccountClaims, kp nkeys.KeyPair) (string, error) {
	tok, err := ac.Encode(kp)
	if !errors.Is(err, jwt.ErrTokenTooLarge) {
		return tok, err
	}
	// Encode has filled ac before it measured, so the claims are what the token would have carried. The header is
	// that of any small token signed with the same key.
	small, herr := jwt.NewAccountClaims(ac.Subject).Encode(kp)
	if herr != nil {
		return "", err
	}
	payload, jerr := json.Marshal(ac)
	if jerr != nil {
		return "", err
	}
	return "", &OverCapError{
		Bytes:       strings.IndexByte(small, '.') + 1 + base64.RawURLEncoding.EncodedLen(len(payload)) + 1 + ed25519SigChars,
		Keys:        len(ac.SigningKeys),
		Revocations: len(ac.Revocations),
		err:         err,
	}
}

// accountLen is the length of the token SignAccount would return, also for one over the library's cap.
func accountLen(ac *jwt.AccountClaims, kp nkeys.KeyPair) (int, error) {
	tok, err := SignAccount(ac, kp)
	var over *OverCapError
	if errors.As(err, &over) {
		return over.Bytes, nil
	}
	return len(tok), err
}
