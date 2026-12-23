package policyapply

import (
	"context"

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
