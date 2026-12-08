package policyserve

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

type settleFx struct {
	acct    nkeys.KeyPair
	pub     string
	signers map[string]string
}

func perms(allow ...string) jwt.Permissions {
	var p jwt.Permissions
	p.Pub.Allow.Add(allow...)
	return p
}

func newFx(t *testing.T, senders ...string) *settleFx {
	t.Helper()
	acct, _ := nkeys.CreateAccount()
	pub, _ := acct.PublicKey()
	fx := &settleFx{acct: acct, pub: pub, signers: map[string]string{}}
	for _, s := range senders {
		kp, _ := nkeys.CreateAccount()
		p, _ := kp.PublicKey()
		fx.signers[s] = p
	}
	return fx
}

// token signs an account JWT carrying a scoped signer per (sender -> perms), and the revocations.
func (fx *settleFx) token(t *testing.T, tmpl map[string]jwt.Permissions, revoked map[string]int64) string {
	t.Helper()
	c := jwt.NewAccountClaims(fx.pub)
	for s, p := range tmpl {
		key, ok := fx.signers[s]
		if !ok {
			kp, _ := nkeys.CreateAccount()
			key, _ = kp.PublicKey()
		}
		us := jwt.NewUserScope()
		us.Key = key
		us.Role = s
		us.Template.Permissions = p
		c.SigningKeys.AddScopedSigner(us)
	}
	for k, at := range revoked {
		c.Revocations = jwt.RevocationList{}
		c.Revocations[k] = at
	}
	tok, err := c.Encode(fx.acct)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func compiled(m map[string]jwt.Permissions) *listset.Compiled {
	c := &listset.Compiled{Owner: "o"}
	for s, p := range m {
		c.Endpoints = append(c.Endpoints, listset.EndpointTemplate{Sender: s, Name: "n", Permissions: p})
	}
	return c
}

func TestSettledSenders(t *testing.T) {
	const a, b = "o.g.a", "o.g.b"
	fx := newFx(t, a, b)
	oldT := map[string]jwt.Permissions{a: perms("x.>"), b: perms("y.>")}
	newT := map[string]jwt.Permissions{a: perms("x.1"), b: perms("y.>")}
	on := fx.token(t, newT, nil)
	old := fx.token(t, oldT, nil)
	base := func(jwts map[string]string) SettleInput {
		return SettleInput{Servers: 2, Account: fx.pub, JWTs: jwts, Prev: compiled(oldT), Target: compiled(newT),
			Signers: fx.signers, Reach: []string{a}}
	}
	t.Run("all servers on target", func(t *testing.T) {
		got := SettledSenders(base(map[string]string{"s1": on, "s2": on}))
		if !got[a] || got[b] {
			t.Fatalf("got %v, want only %s", got, a)
		}
	})
	t.Run("one server lagging", func(t *testing.T) {
		if got := SettledSenders(base(map[string]string{"s1": on, "s2": old})); len(got) != 0 {
			t.Fatalf("got %v", got)
		}
	})
	for name, jw := range map[string]map[string]string{
		"missing":      {"s1": on},
		"empty":        {"s1": on, "s2": ""},
		"undecodable":  {"s1": on, "s2": "junk"},
		"other acct":   {"s1": on, "s2": newFx(t).token(t, newT, nil)},
		"extra server": {"s1": on, "s2": on, "s3": on},
	} {
		t.Run(name, func(t *testing.T) {
			if got := SettledSenders(base(jw)); len(got) != 0 {
				t.Fatalf("got %v", got)
			}
		})
	}
	t.Run("dropped group still held", func(t *testing.T) {
		held := fx.token(t, map[string]jwt.Permissions{a: perms("x.1"), b: perms("y.>"), "o.g.c": perms("z")}, nil)
		in := base(map[string]string{"s1": held, "s2": held})
		in.Prev = compiled(map[string]jwt.Permissions{a: perms("x.>"), b: perms("y.>"), "o.g.c": perms("z")})
		if got := SettledSenders(in); len(got) != 0 {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("first policy settles every endpoint", func(t *testing.T) {
		in := base(map[string]string{"s1": on, "s2": on})
		in.Prev, in.Reach = nil, nil
		if got := SettledSenders(in); !got[a] || !got[b] {
			t.Fatalf("got %v", got)
		}
	})
}

func TestSettledSendersRevocation(t *testing.T) {
	const a, gone = "o.g.a", "o.g.gone"
	fx := newFx(t, a)
	tm := map[string]jwt.Permissions{a: perms("x")}
	issued := time.Unix(1000, 0)
	k, _ := nkeys.CreateUser()
	kp, _ := k.PublicKey()
	rec := []policyapply.IssueEntry{{Address: gone, PublicKey: kp, Purpose: policyapply.PurposeIssue, IssuedAt: issued}}
	in := func(s1, s2 string, rec []policyapply.IssueEntry) SettleInput {
		return SettleInput{Servers: 2, Account: fx.pub, JWTs: map[string]string{"s1": s1, "s2": s2},
			Prev: compiled(map[string]jwt.Permissions{a: perms("x"), gone: perms("x")}), Target: compiled(tm),
			Signers: fx.signers, Removed: []string{gone}, Issued: rec}
	}
	rev := fx.token(t, tm, map[string]int64{kp: issued.Unix()})
	plain := fx.token(t, tm, nil)
	if got := SettledSenders(in(rev, rev, rec)); !got[gone] {
		t.Fatalf("revoked on every server: %v", got)
	}
	if got := SettledSenders(in(rev, plain, rec)); got[gone] {
		t.Fatalf("one server without the revocation: %v", got)
	}
	early := fx.token(t, tm, map[string]int64{kp: issued.Unix() - 1})
	if got := SettledSenders(in(rev, early, rec)); got[gone] {
		t.Fatalf("revocation earlier than the issue time: %v", got)
	}
	if got := SettledSenders(in(rev, rev, nil)); got[gone] {
		t.Fatalf("no key in the record: %v", got)
	}
	rec[0].IssuedAt = time.Time{}
	if got := SettledSenders(in(rev, rev, rec)); got[gone] {
		t.Fatalf("no issue time: %v", got)
	}
}

type fakeWit map[policyapply.WitnessKey]bool

func (f fakeWit) Closed(context.Context) (map[policyapply.WitnessKey]bool, error) { return f, nil }

func TestSettledWitnesses(t *testing.T) {
	w := SettledWitnesses{Inner: fakeWit{{Server: "s1", Sender: "b"}: false}, Servers: []string{"s1", "s2"}, Senders: map[string]bool{"a": true}}
	got, err := w.Closed(context.Background())
	if err != nil || !got[policyapply.WitnessKey{Server: "s2", Sender: "a"}] || got[policyapply.WitnessKey{Server: "s1", Sender: "b"}] {
		t.Fatalf("%v %v", got, err)
	}
}
