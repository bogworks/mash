package policyapply

import (
	"context"
	"slices"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/store"
)

// A revocation list names a post-quantum key by its ID, not by its public key: its revocation is found when it is
// there, and missed when it is gone, whether or not the issue record marks the key as revoked.
func TestOwnKeysFindAPostQuantumKeysRevocation(t *testing.T) {
	kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	id := apply.RevocationKey(pub)
	if id == pub {
		t.Fatal("the key is listed by its public key")
	}
	at := func(ts int64) *jwt.AccountClaims {
		return &jwt.AccountClaims{Account: jwt.Account{Revocations: jwt.RevocationList{id: ts}}}
	}
	gone := &jwt.AccountClaims{}
	for _, marked := range []string{"", "1970-01-01T00:16:40Z"} {
		own, err := ReadOwnKeys(context.Background(), ownRecord{recs: []store.Issued{{PublicKey: pub, RevokedAt: marked}}})
		if err != nil {
			t.Fatal(err)
		}
		if got := append(own.Lost(at(1000), at(1000)), own.Unrevoked(at(1000))...); len(got) != 0 {
			t.Errorf("marked %q, revoked: %v is lost", marked, got)
		}
		for name, have := range map[string]*jwt.AccountClaims{"gone": gone, "dated earlier": at(999)} {
			if got := own.Lost(have, at(1000)); !slices.Equal(got, []string{id}) {
				t.Errorf("marked %q, %s: lost %v", marked, name, got)
			}
		}
		if got := own.Unrevoked(gone); (len(got) == 1) != (marked != "") {
			t.Errorf("marked %q, gone: unrevoked %v", marked, got)
		}
	}
}
