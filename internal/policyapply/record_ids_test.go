package policyapply

import (
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// Two records that share a jti are named apart; others by the short jti alone (#2700).
func TestRecordIDsTellRecordsWithOneJTIApart(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	pub, _ := acct.PublicKey()
	encode := func(tag string) string {
		ac := jwt.NewAccountClaims(pub)
		ac.Tags.Add(tag)
		tok, err := ac.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	id := func(tok string) string {
		c, err := jwt.DecodeAccountClaims(tok)
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	var a, b string
	for range 1000 {
		if a, b = encode("a"), encode("b"); id(a) == id(b) {
			break
		}
	}
	if id(a) != id(b) {
		t.Fatal("two records never shared a jti")
	}
	got := RecordIDs(a, b)
	if got[0] == got[1] {
		t.Errorf("both records are named %s", got[0])
	}
	if got := RecordIDs(a, a); got[0] != got[1] || len(got[0]) != len(RecordIDs(a)[0]) {
		t.Errorf("one record twice is named %v", got)
	}
}
