package policyserve

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
)

// The kept signers are the other owners' endpoint keys that the account JWT carries; an endpoint whose owner merely starts
// with the owner's name, without the dot, is another owner's. A key store key of another owner that the JWT does not
// carry is neither kept (the gate would require it) nor retained by Sign (the target would lack it).
func TestKeptSignersAreOtherOwnersEndpointsInTheJWT(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	apub := pubOf(acct)
	keys := storeKeys{op: op, endpoints: map[string]nkeys.KeyPair{
		"foo.c.x": newEndpointKey(), "bar.x.a": newEndpointKey(), "foobar.y.a": newEndpointKey(), "baz.absent.a": newEndpointKey(),
	}}
	ac := jwt.NewAccountClaims(apub)
	for _, g := range []string{"foo.c.x", "bar.x.a", "foobar.y.a"} { // baz.absent is in the key store only
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = pubOf(keys.endpoints[g]), g
		ac.SigningKeys.AddScopedSigner(sc)
	}
	tok, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := apply.NewTrust(pubOf(op), "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(5 * time.Second)
	iss := &Issuer{Ctx: context.Background(), Keys: keys, Resolver: oneJWT{tok}, Account: apub, Trust: trust, Servers: 1, Owner: "foo",
		Now: func() time.Time { return now }}
	got, err := iss.Kept(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"bar.x.a": pubOf(keys.endpoints["bar.x.a"]), "foobar.y.a": pubOf(keys.endpoints["foobar.y.a"])}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	c, err := listset.Compile(listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
			{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := iss.Sign(listset.Record{}, c)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := jwt.DecodeAccountClaims(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, pub := range got {
		scopeOf(t, signed, pub) // every kept key is retained
	}
	if _, ok := signed.SigningKeys.GetScope(pubOf(keys.endpoints["baz.absent.a"])); ok {
		t.Error("a key store key that the account JWT did not carry was added")
	}
}

// The configured account signing key is a plain signing key of the account JWT that is mash's own: it is not refused
// as foreign, Kept does not list it, and Sign leaves it in place. Another tool's scoped key beside it is carried too
// (ADR 0204), whatever its template.
func TestSignKeepsTheConfiguredAccountSigningKey(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	apub := pubOf(acct)
	signing := newEndpointKey()
	keys := storeKeys{op: op, endpoints: map[string]nkeys.KeyPair{"foo.c.x": newEndpointKey()}, signing: signing}
	build := func(extra string, add func(*jwt.AccountClaims, string)) *Issuer {
		ac := jwt.NewAccountClaims(apub)
		ac.SigningKeys.Add(pubOf(signing))
		if extra != "" {
			add(ac, extra)
		}
		tok, err := ac.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		trust, err := apply.NewTrust(pubOf(op), "")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().Add(5 * time.Second)
		return &Issuer{Ctx: context.Background(), Keys: keys, Resolver: oneJWT{tok}, Account: apub, Trust: trust, Servers: 1, Owner: "foo",
			Now: func() time.Time { return now }}
	}
	c, err := listset.Compile(listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
			{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	iss := build("", nil)
	if k, err := iss.Kept(context.Background(), 2); err != nil || len(k) != 0 {
		t.Fatalf("Kept: %v %v", k, err)
	}
	out, err := iss.Sign(listset.Record{Generation: 2}, c)
	if err != nil {
		t.Fatalf("Sign refused the account signing key: %v", err)
	}
	signed, err := jwt.DecodeAccountClaims(out)
	if err != nil {
		t.Fatal(err)
	}
	if !signed.SigningKeys.Contains(pubOf(signing)) {
		t.Error("the account signing key was dropped")
	}
	if sc, _ := signed.SigningKeys.GetScope(pubOf(signing)); sc != nil {
		t.Error("the account signing key became scoped")
	}
	scopeOf(t, signed, pubOf(keys.endpoints["foo.c.x"]))
	// another tool's scoped key beside it is carried
	if _, err := build(pubOf(newEndpointKey()), addForeignScoped).Sign(listset.Record{Generation: 2}, c); err != nil {
		t.Errorf("another tool's scoped signing key was refused: %v", err)
	}
	// so is a zone-shaped scoped key: the key store, not the template, tells foreign keys
	if _, err := build(pubOf(newEndpointKey()), addZoneKey).Sign(listset.Record{Generation: 2}, c); err != nil {
		t.Errorf("a zone-shaped scoped signing key was refused: %v", err)
	}
}
