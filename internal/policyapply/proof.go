package policyapply

import (
	"context"
	"slices"

	"github.com/bogworks/mash/internal/apply"
)

// WriteProof is the outcome of ProveWrite: the servers proved by the account record they apply (ByApplied), the
// servers that have not loaded the account and are proved by their stored record (ByStored), and, for every other
// server of the push, the plain reason it is not proved.
type WriteProof = apply.WriteProof

// ProveWrite proves that every server in servers (the set the push went to) applies the account record pushed, by
// the same rule as mashctl's revoke (apply.Prove). A server that answers the account INFO request with a record is
// proved when that record is pushed, the whole signed token. A server that answers that it has not loaded the account is
// proved when every stored record the claims lookup returns is pushed byte for byte and pushed passes the local
// check against trust: its issuer and signature are the operator key or a signing key the operator permits. Anything
// else (another record, a stored record that differs, no answer, any other error, a pushed record that fails the local
// check) is not proved. It never uses the push reply. Only a short jti is shown, never a token.
func ProveWrite(ctx context.Context, cl Cluster, account, pushed string, servers []apply.ServerRef, trust apply.Trust) (WriteProof, error) {
	return apply.Prove(ctx, cl, account, pushed, servers, trust)
}

// toProve is the servers a push is proved on: those it went to, those there are now, and each server that answered it
// without being listed (unlisted, by name). One that took the push and is gone since does not answer, so it is not
// proved, and is not made up for by another in its place. An unlisted one that is not there now is known by name only.
func toProve(to, now []apply.ServerRef, unlisted []string) []apply.ServerRef {
	out := append(slices.Clone(to), now...)
	for _, n := range unlisted {
		if n == "" || !slices.ContainsFunc(out, func(r apply.ServerRef) bool { return r.Name == n }) {
			out = append(out, apply.ServerRef{Name: n})
		}
	}
	return out
}

// unlistedAcks is the names of the servers that answered a push, whatever they answered, and are not in names. An
// answer that names no server is one of them ("").
func unlistedAcks(names []string, acks []apply.ServerAck) []string {
	var out []string
	for _, a := range acks {
		if !slices.Contains(names, a.Server) && !slices.Contains(out, a.Server) {
			out = append(out, a.Server)
		}
	}
	return out
}
