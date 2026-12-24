package policyapply

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/store"
)

type owedRecord struct {
	recs   []store.Issued
	absent bool
}

func (r owedRecord) Issued(context.Context) ([]store.Issued, bool, error) {
	return r.recs, !r.absent, nil
}

// What a write owes the account: mash's revocations of the record in force at their dates, those the issue record names
// that no record in force does, and the write's own keys. Another tenant's is never among them, and no date is lowered.
func TestOwedRevocations(t *testing.T) {
	ctx := context.Background()
	key := func() string { u, _ := nkeys.CreateUser(); p, _ := u.PublicKey(); return p }
	pq, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	if err != nil {
		t.Fatal(err)
	}
	long, err := pq.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	longID := apply.RevocationKey(long)
	if longID == long {
		t.Fatal("a post-quantum key is listed by its public key")
	}
	inForce, since, unreadable, foreign, user, later := key(), key(), key(), key(), key(), key()
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	acctPub, _ := acct.PublicKey()
	ac := jwt.NewAccountClaims(acctPub)
	ac.RevokeAt(inForce, time.Unix(100, 0))
	ac.RevokeAt(long, time.Unix(110, 0))
	ac.RevokeAt(foreign, time.Unix(120, 0))
	ac.RevokeAt(later, time.Unix(900, 0))
	tok, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	stamp := func(at int64) string { return time.Unix(at, 0).UTC().Format(time.RFC3339) }
	record := owedRecord{recs: []store.Issued{
		{PublicKey: inForce, RevokedAt: stamp(50)}, // the date of the record in force is the one that counts
		{PublicKey: long},
		{PublicKey: since, RevokedAt: stamp(130)},
		{PublicKey: unreadable, RevokedAt: "yesterday"},
		{PublicKey: user},
		{PublicKey: later},
	}}
	at := time.Unix(500, 0)
	owed, err := ReadOwedRevocations(ctx, tok, record, []string{user, later}, at)
	if err != nil {
		t.Fatal(err)
	}
	none := &jwt.AccountClaims{}
	want := jwt.RevocationList{inForce: 100, longID: 110, since: 130, unreadable: 500, user: 500, later: 900}
	if got := owed.Missing(none); !maps.Equal(got, want) {
		t.Errorf("missing from an empty record: %v, want %v", got, want)
	}
	// Earlier than owed is missing for the record in force and the write's keys; a key only the issue record calls
	// revoked just has to be revoked.
	have := &jwt.AccountClaims{}
	have.Revocations = jwt.RevocationList{inForce: 99, longID: 111, since: 1, unreadable: 1, user: 499, later: 901}
	if got, want := owed.Missing(have), (jwt.RevocationList{inForce: 100, user: 500}); !maps.Equal(got, want) {
		t.Errorf("missing = %v, want %v", got, want)
	}
	owed.AddTo(have)
	if want := (jwt.RevocationList{inForce: 100, longID: 111, since: 1, unreadable: 1, user: 500, later: 901}); !maps.Equal(have.Revocations, want) {
		t.Errorf("added: %v, want %v", have.Revocations, want)
	}
	owed.AddTo(none)
	if !maps.Equal(none.Revocations, want) {
		t.Errorf("added to none: %v", none.Revocations)
	}
	if got := (OwedRevocations{}).Missing(&jwt.AccountClaims{}); len(got) != 0 {
		t.Errorf("the zero value owes %v", got)
	}

	// With no issue record every revocation in force is owed.
	all, err := ReadOwedRevocations(ctx, tok, nil, nil, at)
	if err != nil {
		t.Fatal(err)
	}
	if got := all.Missing(&jwt.AccountClaims{}); !maps.Equal(got, ac.Revocations) {
		t.Errorf("with no issue record: %v", got)
	}
	if _, err := ReadOwedRevocations(ctx, tok, owedRecord{absent: true}, nil, at); err == nil {
		t.Error("an issue record that does not exist was accepted")
	}
}
