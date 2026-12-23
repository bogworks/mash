//go:build policy

package main

import (
	"context"
	"fmt"

	"github.com/nats-io/jwt/v2"

	madmin "github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
)

// unboundShown is how many unbound endpoints the warning lists without --detail.
const unboundShown = 10

// unboundWarning is the warning of REQ-010 (#2307) for the endpoints a policy does not bind: the headline, the names one
// per line, and the hint. With prefix the headline starts with "warning: " (a line for stderr); without it, it is the
// text after that word, as plan keeps its warnings. It is empty for no endpoint.
//
// With hint the last line says how to reissue one: only `policy show` passes it, because a policy is in force there. A
// plan or an apply before the first generation would send the person to a reissue that signs a legacy credential.
func unboundWarning(names []string, detail, prefix, hint bool) []string {
	n := len(names)
	if n == 0 {
		return nil
	}
	head := fmt.Sprintf("%d endpoints issued before this policy are not bound by it", n)
	if n == 1 {
		head = "1 endpoint issued before this policy is not bound by it"
	}
	if prefix {
		head = "warning: " + head
	}
	out := []string{wrapLine(head)}
	shown := names
	if !detail && n > unboundShown {
		shown = names[:unboundShown]
	}
	for _, s := range shown {
		out = append(out, wrapLine("  "+config.Clean(s)))
	}
	if len(shown) < n {
		out = append(out, fmt.Sprintf("  and %d more", n-len(shown)))
	}
	if !hint {
		return out
	}
	return append(out, "hint: mashctl endpoint reissue "+config.Clean(names[0]))
}

// unboundCouldNotHead starts the line for a failed read.
const unboundCouldNotHead = "could not tell which endpoints the policy does not bind: "

// unboundCouldNot is the line for a failed read, without the "warning: " word. Show and plan print it folded at 80
// columns with that word (unboundCouldNotLine); a plan keeps it whole in its JSON warnings.
func unboundCouldNot(err error) string { return unboundCouldNotHead + config.Clean(err.Error()) }

// unboundCouldNotLine is the line for stderr: "warning: " and the text, folded.
func unboundCouldNotLine(text string) string { return cliframe.Fold("warning: " + text) }

// unboundSource is what engine.Unbound reads: the admin's directory and issue records, and the revocations the
// account record holds, which are those the show and the plan read already: the account JWTs the servers apply when
// they were asked, else the JWT the ledger holds for the generation in force. A key counts as revoked only when every
// JWT revokes it, at the earliest of those times.
type unboundSource struct {
	*madmin.Admin
	tokens []string
}

func newUnboundSource(st *policyState) unboundSource {
	u := unboundSource{Admin: st.adm}
	if st.probed != nil {
		for _, s := range st.probed.Servers {
			if s.JWT != "" {
				u.tokens = append(u.tokens, s.JWT)
			}
		}
	}
	if len(u.tokens) == 0 && st.jwts.InForce != "" {
		u.tokens = []string{st.jwts.InForce}
	}
	return u
}

// Revocations is the user public key to revocation time of the revocations every one of the JWTs holds.
func (u unboundSource) Revocations(context.Context) (map[string]int64, error) {
	var out map[string]int64
	for _, tok := range u.tokens {
		c, err := jwt.DecodeAccountClaims(tok)
		if err != nil {
			return nil, fmt.Errorf("read the account record: %w", err)
		}
		if out == nil {
			out = map[string]int64{}
			for k, t := range c.Revocations {
				out[k] = t
			}
			continue
		}
		for k, t := range out {
			if t2, ok := c.Revocations[k]; !ok {
				delete(out, k)
			} else if t2 < t {
				out[k] = t2
			}
		}
	}
	return out, nil
}
