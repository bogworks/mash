package apply

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

// liveRevoke runs RevokeUsers for one fresh user key against the live env.
func liveRevoke(t *testing.T, env *liveEnv) RevokeResult {
	t.Helper()
	ukp, _ := nkeys.CreateUser()
	pub, _ := ukp.PublicKey()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := RevokeUsers(ctx, RevokeParams{Keys: env.ks, Resolver: NATS{Conn: env.sysNC, Inventory: 1, AckWait: 15 * time.Second}, Servers: 1}, []string{pub})
	if err != nil {
		t.Fatalf("RevokeUsers: %v", err)
	}
	return res
}

// On a server no user of the account has connected to, the account is not loaded: its INFO answer is "does not
// exist", and the revocation is proved by the stored record.
func TestRevokeUsersLiveProvedByStoredRecord(t *testing.T) {
	env := startLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := NATS{Conn: env.sysNC, Inventory: 1}.AppliedAll(ctx, env.acctPub)
	if err != nil || len(got) != 1 {
		t.Fatalf("the account should not be loaded yet: %+v, %v", got, err)
	}
	res := liveRevoke(t, env)
	if len(res.ByStored) != 1 || res.ByStored[0] != "s1" || len(res.ByApplied) != 0 {
		t.Fatalf("%+v", res)
	}
	t.Logf("%s", strings.Join(WriteProof{ByApplied: res.ByApplied, ByStored: res.ByStored}.ProvedLines(), "; "))
}

// With a user of the account connected the server has loaded it, and the revocation is proved by the record it applies.
func TestRevokeUsersLiveProvedByAppliedRecord(t *testing.T) {
	env := startLive(t)
	creds, _ := liveCreds(t, env.acctKP)
	nc, err := nats.Connect(env.srv.ClientURL(), nats.Timeout(15*time.Second), nats.UserCredentials(credsFile(t, creds)), nats.NoReconnect())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	res := liveRevoke(t, env)
	if len(res.ByApplied) != 1 || res.ByApplied[0] != "s1" || len(res.ByStored) != 0 {
		t.Fatalf("%+v", res)
	}
	t.Logf("%s", strings.Join(WriteProof{ByApplied: res.ByApplied, ByStored: res.ByStored}.ProvedLines(), "; "))
}

// A record signed by the account key (not the operator) fails the local check, and is not proved by the record the
// server applies: the proof looks at the record in force on the server, never at the push reply.
func TestProveLiveRecordSignedByAnAccountKeyIsNotProved(t *testing.T) {
	env := startLive(t)
	creds, _ := liveCreds(t, env.acctKP)
	nc, err := nats.Connect(env.srv.ClientURL(), nats.Timeout(15*time.Second), nats.UserCredentials(credsFile(t, creds)), nats.NoReconnect())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	trust, err := LoadTrust(env.ks)
	if err != nil {
		t.Fatal(err)
	}
	r := NATS{Conn: env.sysNC, Inventory: 1, AckWait: 15 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cur, err := r.Lookup(ctx, env.acctPub)
	if err != nil {
		t.Fatal(err)
	}
	c, err := jwt.DecodeAccountClaims(cur)
	if err != nil {
		t.Fatal(err)
	}
	for time.Now().Unix() <= c.IssuedAt { // a server keeps the newer of two records; an issue time has one-second resolution
		time.Sleep(20 * time.Millisecond)
	}
	c.Name = "signed-by-account-key"
	bad, err := c.Encode(env.acctKP)
	if err != nil {
		t.Fatal(err)
	}
	// the local check refuses it before any push of mashctl's
	if err := CheckBeforePush(bad, env.acctPub, trust); err == nil {
		t.Fatal("the local check accepted a record signed by the account key")
	}
	// pushed directly, with the transport, to show that the push reply is not the proof
	set, err := r.Servers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	acks, err := r.Push(ctx, bad, set.Names)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("push answers: %+v", acks)
	p, err := Prove(ctx, r, env.acctPub, bad, set.Servers, trust)
	if err != nil {
		t.Fatal(err)
	}
	if p.All() || len(p.NotProved) != 1 || len(p.ByApplied) != 0 || len(p.ByStored) != 0 {
		t.Fatalf("%+v", p)
	}
	t.Logf("not proved: s1 %s", p.NotProved["s1"])
	if !strings.Contains(p.NotProved["s1"], "the pushed record fails the local check") {
		t.Fatalf("a loaded server should be refused by the local check: %q", p.NotProved["s1"])
	}
}
