package policyapply

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
)

// liveTrust is the local check's trust: the env's operator key.
func liveTrust(t *testing.T, e *at010Env) apply.Trust {
	t.Helper()
	tr, err := apply.NewTrust(at010Must(e.op.PublicKey()), "")
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// AT-024 core: a push reply is no proof of a write. On a real nats-server in operator mode with a full resolver, an
// account record signed by an account signing key (not the operator) is not the record the server applies, and
// ProveWrite reports it not proved from the record each server applies; an operator-signed repair is proved again.
func TestProveWriteLiveMisSignedPush(t *testing.T) {
	if testing.Short() {
		t.Skip("live server")
	}
	e := newLiveEnvN(t, set1(), false, 2)
	ctx := context.Background()
	e.waitServers(ctx)
	servers := e.names()
	refs := e.refs(ctx)
	trust := liveTrust(t, e)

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
	p, err := ProveWrite(ctx, e.cluster, e.acctPub, good, refs, trust)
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
	p, err = ProveWrite(ctx, e.cluster, e.acctPub, bad, refs, trust)
	if err != nil {
		t.Fatal(err)
	}
	if p.All() || len(p.NotProved) != 2 || len(p.ByApplied) != 0 {
		t.Fatalf("mis-signed push proved: %+v", p)
	}
	t.Logf("not proved: s1 %s; s2 %s", p.NotProved["s1"], p.NotProved["s2"])
	if p, err = ProveWrite(ctx, e.cluster, e.acctPub, good, refs, trust); err != nil || !p.All() {
		t.Fatalf("the old record should still be enforced: %+v, %v", p, err)
	}

	// (3) an operator-signed repair is proved again.
	fix := next(e.op, addScoped)
	e.pushTo(ctx, fix, servers...)
	if p, err = ProveWrite(ctx, e.cluster, e.acctPub, fix, refs, trust); err != nil || !p.All() {
		t.Fatalf("repair not proved: %+v, %v", p, err)
	}
}

// A server with no user of the account connected has not loaded it, so it applies no record of its own to show: the
// write is proved by its stored record. With a user connected it is proved by the record it applies. A record signed
// by an account signing key is proved by neither.
func TestProveWriteLiveStoredThenApplied(t *testing.T) {
	if testing.Short() {
		t.Skip("live server")
	}
	e := newLiveEnvN(t, set1(), false, 2)
	ctx := context.Background()
	e.waitServers(ctx)
	servers := e.names()
	refs := e.refs(ctx)
	trust := liveTrust(t, e)

	next := func(sign nkeys.KeyPair) string {
		e.waitNewSecond()
		e.mu.Lock()
		cur := e.cur
		e.mu.Unlock()
		c := at010Must(jwt.DecodeAccountClaims(cur))
		sc := jwt.NewUserScope()
		sc.Key = at010Must(at010Must(nkeys.CreateAccount()).PublicKey())
		sc.Role = "extra"
		c.SigningKeys.AddScopedSigner(sc)
		return at010Must(c.Encode(sign))
	}

	// (1) no user connected anywhere: proved by the stored record on both servers.
	tok1 := next(e.op)
	e.pushTo(ctx, tok1, servers...)
	p, err := ProveWrite(ctx, e.cluster, e.acctPub, tok1, refs, trust)
	if err != nil || !p.All() || len(p.ByStored) != 2 || len(p.ByApplied) != 0 {
		t.Fatalf("want both proved by stored record: %+v, %v", p, err)
	}
	t.Logf("no user connected: by stored %v, by applied %v", p.ByStored, p.ByApplied)

	// (2) a user connected to s1 only: s1 is proved by the applied record, s2 by its stored record.
	creds, _ := e.realUser(ProbeCred{Sender: "foo.c.core", Name: "core", Tags: []string{"c"}})
	nc, err := connectTo(ctx, "s1", e.urls["s1"], creds, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	tok2 := next(e.op)
	e.pushTo(ctx, tok2, servers...)
	p, err = ProveWrite(ctx, e.cluster, e.acctPub, tok2, refs, trust)
	if err != nil || !p.All() || len(p.ByApplied) != 1 || p.ByApplied[0] != "s1" || len(p.ByStored) != 1 || p.ByStored[0] != "s2" {
		t.Fatalf("want s1 by applied and s2 by stored: %+v, %v", p, err)
	}
	t.Logf("user on s1: by applied %v, by stored %v", p.ByApplied, p.ByStored)

	// (3) a record signed by an account signing key, pushed to both: not proved on either.
	bad := next(e.acct)
	if _, err := e.cluster.Push(ctx, bad, servers); err != nil {
		t.Fatal(err)
	}
	p, err = ProveWrite(ctx, e.cluster, e.acctPub, bad, refs, trust)
	if err != nil || p.All() || len(p.NotProved) != 2 {
		t.Fatalf("want neither proved: %+v, %v", p, err)
	}
	t.Logf("account-key-signed record: s1 %s; s2 %s", p.NotProved["s1"], p.NotProved["s2"])
}

// Only s1 is listed: s2 answers the INFO request too, and is judged anyway. A record neither server applies is not
// proved, and s2, unlisted, is among the servers not proved.
func TestProveWriteLiveUnlistedServerIsJudged(t *testing.T) {
	if testing.Short() {
		t.Skip("live server")
	}
	e := newLiveEnvN(t, set1(), false, 2)
	ctx := context.Background()
	e.waitServers(ctx)
	trust := liveTrust(t, e)
	refs := e.refs(ctx)
	var listed []apply.ServerRef
	for _, r := range refs {
		if r.Name == "s1" {
			listed = append(listed, r)
		}
	}
	if len(listed) != 1 || len(refs) != 2 {
		t.Fatalf("refs %+v", refs)
	}
	creds, _ := e.realUser(ProbeCred{Sender: "foo.c.core", Name: "core", Tags: []string{"c"}})
	for n, u := range e.urls {
		nc, err := connectTo(ctx, n, u, creds, 5*time.Second)
		if err != nil {
			t.Fatalf("connect to %s: %v", n, err)
		}
		t.Cleanup(nc.Close)
	}
	e.waitNewSecond()
	e.mu.Lock()
	cur := e.cur
	e.mu.Unlock()
	c := at010Must(jwt.DecodeAccountClaims(cur))
	sc := jwt.NewUserScope()
	sc.Key = at010Must(at010Must(nkeys.CreateAccount()).PublicKey())
	sc.Role = "extra"
	c.SigningKeys.AddScopedSigner(sc)
	tok := at010Must(c.Encode(e.op))
	e.pushTo(ctx, tok, "s1", "s2")
	p, err := ProveWrite(ctx, e.cluster, e.acctPub, tok, listed, trust)
	if err != nil || !p.All() || p.Proved() != 2 {
		t.Fatalf("s2 is unlisted but judged, and it applies the record: %+v, %v", p, err)
	}
	// A record signed by an account signing key is not applied by either server: the unlisted one is not proved.
	e.waitNewSecond()
	c.Name = "signed-by-account-key"
	bad := at010Must(c.Encode(e.acct))
	if _, err := e.cluster.Push(ctx, bad, []string{"s1", "s2"}); err != nil {
		t.Fatal(err)
	}
	p, err = ProveWrite(ctx, e.cluster, e.acctPub, bad, listed, trust)
	if err != nil || p.All() || len(p.NotProved) != 2 {
		t.Fatalf("both servers, listed or not, are judged: %+v, %v", p, err)
	}
}
