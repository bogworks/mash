package policyserve

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// pushCluster is a one-server cluster that holds the account JWT it was given and every JWT pushed to it.
type pushCluster struct {
	mu     sync.Mutex
	jwt    string
	pushes []string
}

func (c *pushCluster) Servers(context.Context) (apply.ServerSet, error) {
	return apply.ServerSet{Names: []string{"s1"}, Expected: 1}, nil
}

func (c *pushCluster) AccountJWTs(context.Context, string) (map[string]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]string{"s1": c.jwt}, nil
}

func (c *pushCluster) AppliedAll(context.Context, string) (map[string]apply.Applied, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]apply.Applied{"s1": {Name: "s1", JWT: c.jwt}}, nil
}

func (c *pushCluster) LookupAll(context.Context, string, int) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return []string{c.jwt}, nil
}

func (c *pushCluster) Push(_ context.Context, tok string, _ []string) ([]apply.ServerAck, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pushes = append(c.pushes, tok)
	c.jwt = tok
	return []apply.ServerAck{{Server: "s1", ID: "s1", Code: 200}}, nil
}

// An apply over an account carrying another owner's group key and another tool's scoped key succeeds with the real
// Issuer as the Signer, without the caller setting KeptSigners, PlainSigners or ForeignSigners.
func TestRunReadsSignerListsFromTheIssuer(t *testing.T) {
	w := newSignerWorld(t) // account JWT: another tool's scoped key and another owner's (bar.d.x) endpoint key
	tok, err := w.iss.Resolver.Lookup(context.Background(), w.acct)
	if err != nil {
		t.Fatal(err)
	}
	cl := &pushCluster{jwt: tok}
	ls := listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
			{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
	}
	in := policyapply.RunInput{
		Cluster: cl, Prober: noProbe{}, Witnesses: noWitnesses{}, Ledger: policyapply.NewMemLedger(listset.Record{}),
		Account: w.acct, Trust: w.iss.Trust, ListSet: ls, Received: []byte("one"), Now: w.iss.Now,
		Signers: map[string]string{"foo.c.x": pubOf(w.keys.endpoints["foo.c.x"])},
		Signer:  w.iss,
	}
	st, err := policyapply.Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != policyapply.StateApplied || !st.InForce {
		t.Fatalf("%+v", st)
	}
	if len(cl.pushes) != 1 {
		t.Fatalf("pushes = %d", len(cl.pushes))
	}
	claims, err := jwt.DecodeAccountClaims(cl.pushes[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{w.otherOwner, w.plain} {
		if _, ok := claims.SigningKeys.GetScope(key); !ok {
			t.Errorf("the pushed JWT dropped %.8s", key)
		}
	}
	if in.KeptSigners != nil || in.ForeignSigners != nil || in.PlainSigners != nil {
		t.Error("the caller's RunInput was modified")
	}
}

// Servers whose account records differ only by another tenant's revocation are refused all the same: the Issuer never
// picks one of several records, and nothing reconciles them.
func TestRunRefusesServersThatDifferByAnotherTenantsRevocation(t *testing.T) {
	w := newEpWorld(t)
	other := decode(t, w.start)
	u, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	other.Revoke(pubOf(u)) // not a key of mash's
	lagging, err := other.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	cl := newMemCluster(w.start, "s1", "s2")
	cl.jwts["s1"] = lagging
	iss := w.issuer(cl)
	in := policyapply.RunInput{
		Cluster: cl, Prober: noProbe{}, Witnesses: noWitnesses{}, Ledger: policyapply.NewMemLedger(listset.Record{}),
		Account: w.acct, Trust: w.trust, Received: []byte("one"), Now: iss.Now, Signer: iss,
		Signers: map[string]string{"foo.c.x": w.ownKey},
		ListSet: listset.ListSet{
			Owner: "foo",
			Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
				{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
			Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
		},
	}
	_, err = policyapply.Run(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "the servers disagree on the applied account record") {
		t.Fatalf("err = %v", err)
	}
	if n := cl.pushed(); n != 0 {
		t.Errorf("pushes = %d", n)
	}
}

type noProbe struct{}

func (noProbe) Refused(context.Context, string, policyapply.ProbeCred, policyapply.Op, string) (bool, error) {
	return true, nil
}

type noWitnesses struct{}

func (noWitnesses) Closed(context.Context) (map[policyapply.WitnessKey]bool, error) {
	return map[policyapply.WitnessKey]bool{}, nil
}
