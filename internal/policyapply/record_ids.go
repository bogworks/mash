package policyapply

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
)

// RecordIDs names the account records of the signed tokens toks in a message, in their order: each its short jti,
// never the token. The jti is made from the general claims only, so two records signed in the same second share it;
// where two different tokens would be named alike, each of them also gets the start of the SHA-256 of its token.
func RecordIDs(toks ...string) []string {
	ids := make([]string, len(toks))
	for i, tok := range toks {
		if c, err := jwt.DecodeAccountClaims(tok); err == nil {
			ids[i] = apply.ShortJTI(c.ID)
		} else {
			ids[i] = apply.ShortJTI(tok)
		}
	}
	names := append([]string(nil), ids...)
	for i := range toks {
		for j := range toks {
			if ids[i] == ids[j] && toks[i] != toks[j] {
				sum := sha256.Sum256([]byte(toks[i]))
				names[i] = ids[i] + "/" + hex.EncodeToString(sum[:4])
				break
			}
		}
	}
	return names
}
