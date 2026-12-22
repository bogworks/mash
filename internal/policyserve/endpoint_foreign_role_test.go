package policyserve

import (
	"context"
	"testing"

	"github.com/nats-io/jwt/v2"
)

// ADR 0204: a scoped key that is not in the key store is another tool's, whatever its role says.
func TestAddEndpointCarriesAForeignKeyNamedLikeTheEndpoint(t *testing.T) {
	w := newEpWorld(t)
	ac := decode(t, w.start)
	other := pubOf(newEndpointKey())
	sc := jwt.NewUserScope()
	sc.Key, sc.Role = other, newSender
	ac.SigningKeys.AddScopedSigner(sc)
	start, err := ac.Encode(w.keys.op)
	if err != nil {
		t.Fatal(err)
	}
	cl := newMemCluster(start, "s1")
	w.start = start
	tok, done, err := w.issuer(cl).AddEndpoint(context.Background(), w.template)
	if err != nil || done {
		t.Fatalf("done = %v, err = %v", done, err)
	}
	after := decode(t, tok)
	if !after.SigningKeys.Contains(other) || !after.SigningKeys.Contains(w.newKey) {
		t.Error("a key is missing")
	}
}
