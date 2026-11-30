package policyapply

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// AT-024 core: a push reply is no proof of a write. A real nats-server in operator mode with a full resolver answers
// 200 to an account record signed by an account signing key (not the operator), keeps enforcing the old record, and
// ProveWrite reports it not proved; an operator-signed repair is proved again.
func TestProveWriteLiveMisSignedPush(t *testing.T) {
	if testing.Short() {
		t.Skip("live server")
	}
	e := newLiveEnvN(t, set1(), false, 2)
	ctx := context.Background()
	e.waitServers(ctx)
	servers := e.names()

	// A server holds the account in memory once a user of it connects: connect one to every server.
	creds, _ := e.realUser(ProbeCred{Sender: "foo.c.core", Name: "core", Tags: []string{"c"}})
	for n, u := range e.urls {
		nc, err := connectTo(ctx, n, u, creds, 5*time.Second)
		if err != nil {
			t.Fatalf("connect to %s: %v", n, err)
		}
		t.Cleanup(nc.Close)
	}

	next := func(sign nkeys.KeyPair, edit func(*jwt.AccountClaims)) string {
		e.waitNewSecond()
		e.mu.Lock()
		cur := e.cur
		e.mu.Unlock()
		c, err := jwt.DecodeAccountClaims(cur)
		if err != nil {
			t.Fatal(err)
		}
		edit(c)
		return at010Must(c.Encode(sign))
	}
	addScoped := func(c *jwt.AccountClaims) {
		sc := jwt.NewUserScope()
		sc.Key = at010Must(at010Must(nkeys.CreateAccount()).PublicKey())
		sc.Role = "extra"
		c.SigningKeys.AddScopedSigner(sc)
	}

	// (1) an operator-signed push adding a scoped key is proved.
	good := next(e.op, addScoped)
	e.pushTo(ctx, good, servers...)
	p, err := ProveWrite(ctx, e.cluster, e.acctPub, good, servers)
	if err != nil || !p.All() {
		t.Fatalf("operator-signed push not proved: %+v, %v", p, err)
	}

	// (2) a push signed by an account signing key: the reply is OK, the server enforces the old record.
	bad := next(e.acct, addScoped)
	acks, err := e.cluster.Push(ctx, bad, servers)
	if err != nil {
		t.Fatal(err)
	}
	if len(acks) != 2 || !acks[0].OK() || !acks[1].OK() {
		t.Fatalf("the trap needs an OK push reply: %+v", acks)
	}
	p, err = ProveWrite(ctx, e.cluster, e.acctPub, bad, servers)
	if err != nil {
		t.Fatal(err)
	}
	if p.All() || len(p.NotProved) != 2 {
		t.Fatalf("mis-signed push proved: %+v", p)
	}
	t.Logf("not proved: s1 %s; s2 %s", p.NotProved["s1"], p.NotProved["s2"])
	if p, err = ProveWrite(ctx, e.cluster, e.acctPub, good, servers); err != nil || !p.All() {
		t.Fatalf("the old record should still be enforced: %+v, %v", p, err)
	}

	// (3) an operator-signed repair is proved again.
	fix := next(e.op, addScoped)
	e.pushTo(ctx, fix, servers...)
	if p, err = ProveWrite(ctx, e.cluster, e.acctPub, fix, servers); err != nil || !p.All() {
		t.Fatalf("repair not proved: %+v, %v", p, err)
	}
}
