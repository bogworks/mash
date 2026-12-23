package apply

import (
	"slices"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

func TestChangedParts(t *testing.T) {
	acct, _ := nkeys.CreateAccount()
	apub, _ := acct.PublicKey()
	key := func() string { k, _ := nkeys.CreateAccount(); p, _ := k.PublicKey(); return p }
	mk := func(f func(*jwt.AccountClaims)) *jwt.AccountClaims {
		ac := jwt.NewAccountClaims(apub)
		if f != nil {
			f(ac)
		}
		return ac
	}
	u, _ := nkeys.CreateUser()
	upub, _ := u.PublicKey()
	sk := key()
	cases := []struct {
		name     string
		old, new *jwt.AccountClaims
		want     []string
	}{
		{"same", mk(nil), mk(nil), nil},
		{"jti and iat are no part", mk(func(c *jwt.AccountClaims) { c.ID, c.IssuedAt = "a", 1 }), mk(func(c *jwt.AccountClaims) { c.ID, c.IssuedAt = "b", 2 }), nil},
		{"signing key", mk(nil), mk(func(c *jwt.AccountClaims) { c.SigningKeys.Add(sk) }), []string{"signing keys"}},
		{"scoped key", mk(nil), mk(func(c *jwt.AccountClaims) {
			sc := jwt.NewUserScope()
			sc.Key, sc.Role = sk, "r"
			c.SigningKeys.AddScopedSigner(sc)
		}), []string{"signing keys"}},
		{"revocation", mk(nil), mk(func(c *jwt.AccountClaims) { c.Revoke(upub) }), []string{"revocations"}},
		{"limits", mk(nil), mk(func(c *jwt.AccountClaims) { c.Limits.Conn = 5 }), []string{"limits"}},
		{"exports", mk(nil), mk(func(c *jwt.AccountClaims) { c.Exports = jwt.Exports{{Name: "e", Subject: "e.>", Type: jwt.Stream}} }), []string{"exports"}},
		{"imports", mk(nil), mk(func(c *jwt.AccountClaims) {
			c.Imports = jwt.Imports{{Name: "i", Subject: "i.>", Account: apub, Type: jwt.Stream}}
		}), []string{"imports"}},
		{"issuer and name", mk(nil), mk(func(c *jwt.AccountClaims) { c.Issuer, c.Name = "OTHER", "x" }), []string{"issuer", "name"}},
		{"several, sorted", mk(nil), mk(func(c *jwt.AccountClaims) { c.Revoke(upub); c.Limits.Conn = 5; c.SigningKeys.Add(sk) }), []string{"limits", "revocations", "signing keys"}},
		{"nil old", nil, mk(nil), nil},
	}
	for _, c := range cases {
		got := ChangedParts(c.old, c.new)
		if c.name == "nil old" { // a nil record is an empty one: the subject and signing key map differ
			if len(got) == 0 {
				t.Errorf("%s: nothing named", c.name)
			}
			continue
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
