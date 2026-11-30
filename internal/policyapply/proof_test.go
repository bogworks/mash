package policyapply

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
)

// proofRecord makes an operator-signed account record; tag makes records of one account differ in their jti.
func proofRecord(t *testing.T, op, acct nkeys.KeyPair, tag string) (tok, pub string) {
	t.Helper()
	pub, err := acct.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	c := jwt.NewAccountClaims(pub)
	c.Name = tag
	c.IssuedAt = time.Now().UnixNano() // so two records of one account differ in jti
	tok, err = c.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	return tok, pub
}

func TestProveWrite(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	opPub, _ := op.PublicKey()
	trust, err := apply.NewTrust(opPub, "")
	if err != nil {
		t.Fatal(err)
	}
	acct, _ := nkeys.CreateAccount()
	want, pub := proofRecord(t, op, acct, "new")
	old, _ := proofRecord(t, op, acct, "old")
	other, _ := nkeys.CreateAccount()
	foreign, _ := proofRecord(t, op, other, "x")
	// a record signed by the account key itself: not the operator, not a permitted signing key
	badSigned, _ := proofRecord(t, acct, acct, "bad")
	ctx := context.Background()

	cases := []struct {
		name    string
		held    map[string]string // the applied record; "" is a server that has not loaded the account
		stored  map[string]string // the stored records; nil: as held
		servers []string
		pushed  string
		all     bool
		applied int
		byStore int
		reasons map[string]string
		err     bool
	}{
		{"all match", map[string]string{"s1": want, "s2": want}, nil, []string{"s2", "s1"}, want, true, 2, 0, nil, false},
		{"one different jti", map[string]string{"s1": want, "s2": old}, nil, []string{"s1", "s2"}, want, false, 1, 0, map[string]string{"s2": "applies another record"}, false},
		{"one missing", map[string]string{"s1": want}, nil, []string{"s1", "s2"}, want, false, 1, 0, map[string]string{"s2": "did not answer"}, false},
		{"one undecodable", map[string]string{"s1": want, "s2": "junk"}, nil, []string{"s1", "s2"}, want, false, 1, 0, map[string]string{"s2": "answered with a record that does not decode"}, false},
		{"unlisted responder with an old jti is not proved", map[string]string{"s1": want, "s9": old}, nil, []string{"s1"}, want, false, 1, 0, map[string]string{"s9": "applies another record"}, false},
		{"unlisted responder with the pushed jti is proved", map[string]string{"s1": want, "s9": want}, nil, []string{"s1"}, want, true, 2, 0, nil, false},
		{"no listed servers: the responder is judged", map[string]string{"s1": want}, nil, nil, want, true, 1, 0, nil, false},
		{"not loaded, stored is the pushed record", map[string]string{"s1": want, "s2": ""}, map[string]string{"s1": want, "s2": want}, []string{"s1", "s2"}, want, true, 1, 1, nil, false},
		{"not loaded, stored differs", map[string]string{"s1": want, "s2": ""}, map[string]string{"s1": want, "s2": old}, []string{"s1", "s2"}, want, false, 1, 0, map[string]string{"s2": "has not loaded the account, and a stored record is not the pushed one"}, false},
		{"not loaded, stored record missing", map[string]string{"s1": ""}, map[string]string{}, []string{"s1"}, want, false, 0, 0, map[string]string{"s1": "has not loaded the account, and only 0 of 1"}, false},
		{"not loaded, pushed fails the local check", map[string]string{"s1": ""}, map[string]string{"s1": badSigned}, []string{"s1"}, badSigned, false, 0, 0, map[string]string{"s1": "has not loaded the account, and the pushed record fails the local check"}, false},
		{"other account", map[string]string{"s1": want}, nil, []string{"s1"}, foreign, false, 0, 0, nil, true},
		{"pushed does not decode", map[string]string{"s1": want}, nil, []string{"s1"}, "junk", false, 0, 0, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newCluster("", "s1")
			f.jwts = c.held
			f.stored = c.stored
			var listed []apply.ServerRef
			for _, n := range c.servers {
				listed = append(listed, apply.ServerRef{ID: n, Name: n})
			}
			p, err := ProveWrite(ctx, f, pub, c.pushed, listed, trust)
			if (err != nil) != c.err {
				t.Fatalf("err = %v", err)
			}
			if c.err {
				return
			}
			if p.All() != c.all || len(p.ByApplied) != c.applied || len(p.ByStored) != c.byStore {
				t.Fatalf("proof = %+v", p)
			}
			for s, prefix := range c.reasons {
				if got := p.NotProved[s]; !strings.HasPrefix(got, prefix) {
					t.Fatalf("%s: reason %q, want prefix %q", s, got, prefix)
				}
			}
		})
	}
}
