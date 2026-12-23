package policyapply

import (
	"encoding/json"
	"fmt"

	"github.com/nats-io/jwt/v2"
)

// HoldsCommitted reports whether the account JWT a server holds (held) is the generation the ledger committed
// (committed): the committed JWT itself, or the committed JWT with revocations added since. In plain words: every
// claim other than the claims ID (jti), the issued-at time and the revocations is equal, and every committed
// revocation of mash's (own; nil: every one) is still kept at a time no earlier than committed (KeepsRevocations);
// extra revocations are allowed, and another tenant may have removed its own.
// The reason is empty when it holds, and says why not otherwise.
//
// The apply gate's probe revocations re-sign the account JWT after the commit, so a server that is on the committed
// generation can hold a JWT that is not the committed string; a limit, a signing key, its scope or its permissions
// that differ are a different generation, not a re-signing. jwt.DecodeAccountClaims verifies each token's signature
// against its issuer, so a token that does not verify is never read. ADR 0234 amends ADR 0117 (an exact match).
func HoldsCommitted(held, committed string, own OwnKeys) (bool, string) {
	if committed == "" {
		return false, "no committed JWT"
	}
	if held == committed {
		return true, ""
	}
	hc, err := jwt.DecodeAccountClaims(held)
	if err != nil {
		return false, fmt.Sprintf("the held account JWT does not decode: %v", err)
	}
	cc, err := jwt.DecodeAccountClaims(committed)
	if err != nil {
		return false, fmt.Sprintf("the committed account JWT does not decode: %v", err)
	}
	hj, herr := claimsWithoutRevocations(hc)
	cj, cerr := claimsWithoutRevocations(cc)
	if herr != nil || cerr != nil {
		return false, "the account claims cannot be compared"
	}
	if string(hj) != string(cj) {
		return false, "claims other than revocations differ"
	}
	if err := KeepsRevocations(committed, true, held, own); err != nil {
		return false, err.Error()
	}
	return true, ""
}

// claimsWithoutRevocations encodes a copy of c with its claims ID, issued-at time and revocations cleared.
func claimsWithoutRevocations(c *jwt.AccountClaims) ([]byte, error) {
	cp := *c
	cp.ID, cp.IssuedAt, cp.Revocations = "", 0, nil
	return json.Marshal(&cp)
}
