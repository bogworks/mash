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
// without being listed (unlisted). One that took the push and is gone since does not answer, so it is not proved, and
// is not made up for by another in its place, one of the same name included. An answer without an ID is known by name
// only: it counts as the server of that name.
func toProve(to, now, unlisted []apply.ServerRef) []apply.ServerRef {
	out := append(slices.Clone(to), now...)
	for _, u := range unlisted {
		if !slices.ContainsFunc(out, func(r apply.ServerRef) bool {
			if u.ID != "" {
				return r.ID == u.ID
			}
			return u.Name != "" && r.Name == u.Name
		}) {
			out = append(out, u)
		}
	}
	return out
}

// unlistedAcks is the servers that answered a push, whatever they answered, and are not in set, the one it went to.
// They are told apart by ID, and by name where the answer or the set has no ID. An answer that names no server is one
// of them.
func unlistedAcks(set apply.ServerSet, acks []apply.ServerAck) []apply.ServerRef {
	var out []apply.ServerRef
	for _, a := range acks {
		listed := slices.Contains(set.Names, a.Server)
		if a.ID != "" {
			listed = slices.ContainsFunc(set.Servers, func(r apply.ServerRef) bool {
				return r.ID == a.ID || r.ID == "" && r.Name == a.Server
			})
		}
		if ref := (apply.ServerRef{ID: a.ID, Name: a.Server}); !listed && !slices.Contains(out, ref) {
			out = append(out, ref)
		}
	}
	return out
}
