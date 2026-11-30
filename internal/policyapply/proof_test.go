package policyapply

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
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
	acct, _ := nkeys.CreateAccount()
	want, pub := proofRecord(t, op, acct, "new")
	old, _ := proofRecord(t, op, acct, "old")
	other, _ := nkeys.CreateAccount()
	foreign, _ := proofRecord(t, op, other, "x")
	ctx := context.Background()

	cases := []struct {
		name    string
		held    map[string]string
		servers []string
		pushed  string
		all     bool
		proved  int
		reasons map[string]string
		err     bool
	}{
		{"all match", map[string]string{"s1": want, "s2": want}, []string{"s2", "s1"}, want, true, 2, nil, false},
		{"one different jti", map[string]string{"s1": want, "s2": old}, []string{"s1", "s2"}, want, false, 1, map[string]string{"s2": "enforces another record"}, false},
		{"one missing", map[string]string{"s1": want}, []string{"s1", "s2"}, want, false, 1, map[string]string{"s2": "did not answer"}, false},
		{"one empty", map[string]string{"s1": want, "s2": ""}, []string{"s1", "s2"}, want, false, 1, map[string]string{"s2": "does not hold the account"}, false},
		{"one undecodable", map[string]string{"s1": want, "s2": "junk"}, []string{"s1", "s2"}, want, false, 1, map[string]string{"s2": "answered with a record that does not decode"}, false},
		{"extra server ignored", map[string]string{"s1": want, "s9": old}, []string{"s1"}, want, true, 1, nil, false},
		{"no servers", map[string]string{"s1": want}, nil, want, false, 0, nil, false},
		{"other account", map[string]string{"s1": want}, []string{"s1"}, foreign, false, 0, nil, true},
		{"pushed does not decode", map[string]string{"s1": want}, []string{"s1"}, "junk", false, 0, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newCluster("", "s1")
			f.jwts = c.held
			p, err := ProveWrite(ctx, f, pub, c.pushed, c.servers)
			if (err != nil) != c.err {
				t.Fatalf("err = %v", err)
			}
			if c.err {
				return
			}
			if p.All() != c.all || len(p.Proved) != c.proved {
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
