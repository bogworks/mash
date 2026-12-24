package joinfile

import (
	"bytes"
	"regexp"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// BarePrivateKey reports whether raw holds a private key (an nkey seed or a PEM private key) and is neither a creds
// file nor a join file. Such a file is never replaced, by mashctl or by mash join (ADR 0213).
func BarePrivateKey(raw []byte) bool {
	return (holdsSeed(raw) || pemPrivateKey.Match(raw)) && !isCredsOrJoin(raw)
}

// pemPrivateKey is the first line of a PEM private key: a CA's or a server's, say.
var pemPrivateKey = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----`)

// holdsSeed reports whether a word of raw is an nkey seed, of any kind.
func holdsSeed(raw []byte) bool {
	notBase32 := func(r rune) bool { return (r < 'A' || r > 'Z') && (r < '2' || r > '7') }
	for _, w := range bytes.FieldsFunc(raw, notBase32) {
		if _, _, seed, err := nkeys.DecodeSeedWithAlg(w); err == nil { // DecodeSeed refuses a post-quantum seed
			clear(seed)
			return true
		}
	}
	return false
}

// isCredsOrJoin reports whether raw is a join file, or a creds file: a user JWT and a user seed.
func isCredsOrJoin(raw []byte) bool {
	if _, err := Parse(raw); err == nil {
		return true
	}
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return false
	}
	if _, err := jwt.DecodeUserClaims(tok); err != nil {
		return false
	}
	kp, err := jwt.ParseDecoratedUserNKey(raw)
	if err != nil {
		return false
	}
	kp.Wipe()
	return true
}
