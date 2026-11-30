package policyapply

import (
	"context"
	"fmt"
	"sort"

	"github.com/nats-io/jwt/v2"
)

// WriteProof is the outcome of ProveWrite: the servers that enforce the pushed account record, and, for every other
// server of the push, the plain reason it is not proved.
type WriteProof struct {
	Proved    []string
	NotProved map[string]string // server -> reason
}

// All reports whether every server of the push is proved. A proof of no server is not a proof.
func (p WriteProof) All() bool { return len(p.NotProved) == 0 && len(p.Proved) > 0 }

// ProveWrite proves that every server in servers (the set the push went to) enforces the account record pushed, by
// comparing the record ID (jti) each server reports from its running state (cl.AccountJWTs, the account detail a
// server answers to a system-account ping) with the jti of pushed. It never uses the push reply or the claims lookup:
// a server answers 200 to a record it rejected and serves that record on lookup while it keeps enforcing the old
// one. Only the jti is compared and shown, never a token. A server that did not answer, does not hold the account,
// answered with a record that does not decode, or enforces another jti is not proved. A server that answered but is
// not in servers is ignored.
func ProveWrite(ctx context.Context, cl Cluster, account, pushed string, servers []string) (WriteProof, error) {
	want, err := jwt.DecodeAccountClaims(pushed)
	if err != nil {
		return WriteProof{}, fmt.Errorf("the pushed account record does not decode: %w", err)
	}
	if want.Subject != account {
		return WriteProof{}, fmt.Errorf("the pushed record is for account %s, not %s", want.Subject, account)
	}
	held, err := cl.AccountJWTs(ctx, account)
	if err != nil {
		return WriteProof{}, fmt.Errorf("asking the servers for the account record: %w", err)
	}
	names := append([]string(nil), servers...)
	sort.Strings(names)
	p := WriteProof{NotProved: map[string]string{}}
	for _, n := range names {
		tok, ok := held[n]
		switch {
		case !ok:
			p.NotProved[n] = "did not answer"
			continue
		case tok == "":
			p.NotProved[n] = "does not hold the account"
			continue
		}
		got, derr := jwt.DecodeAccountClaims(tok)
		switch {
		case derr != nil:
			p.NotProved[n] = "answered with a record that does not decode"
		case got.ID != want.ID:
			p.NotProved[n] = "enforces another record (jti " + shortJTI(got.ID) + ")"
		default:
			p.Proved = append(p.Proved, n)
		}
	}
	return p, nil
}

func shortJTI(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
