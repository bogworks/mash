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

// userJWTBlock is the user JWT of a creds file between its two marker lines, whatever stands between them.
var userJWTBlock = regexp.MustCompile(`(?ms)^-{3,}BEGIN NATS USER JWT-{3,}\r?$.*?^-{3,}END NATS USER JWT-{3,}\r?$`)

// isCredsOrJoin reports whether raw is a join file, or a creds file: one a creds reader accepts, or one with a user-JWT
// block, also when the JWT in it no longer decodes.
func isCredsOrJoin(raw []byte) bool {
	if _, err := Parse(raw); err == nil {
		return true
	}
	return userJWTBlock.Match(raw) || readsAsCreds(raw)
}

// readsAsCreds reports whether either creds reader in use (jwt's, and nkeys', which the NATS client uses) finds a user
// JWT in raw, and raw holds a user seed: its markers may be indented or labelled otherwise.
func readsAsCreds(raw []byte) bool {
	for _, read := range []func([]byte) (string, error){jwt.ParseDecoratedJWT, nkeys.ParseDecoratedJWT} {
		tok, err := read(raw)
		if err != nil {
			continue
		}
		if _, err := jwt.DecodeUserClaims(tok); err != nil {
			continue
		}
		kp, err := jwt.ParseDecoratedUserNKey(raw)
		if err != nil {
			return false
		}
		kp.Wipe()
		return true
	}
	return false
}
