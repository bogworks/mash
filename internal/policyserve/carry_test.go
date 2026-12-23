package policyserve

import (
	"context"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
)

// A stored copy that an unaccepted key signed gives its revocations to every record a write signs, and nothing else
// (#2805).
func TestWritesCarryRevocationsOfAWrongKeyCopy(t *testing.T) {
	writes := map[string]func(w *epWorld, iss *Issuer) (string, error){
		"add": func(w *epWorld, iss *Issuer) (string, error) {
			tok, _, err := iss.AddEndpoint(context.Background(), w.template)
			return tok, err
		},
		"revoke": func(_ *epWorld, iss *Issuer) (string, error) {
			u, _ := nkeys.CreateUser()
			return iss.Revoke(context.Background(), []string{pubOf(u)})
		},
		"sign": func(_ *epWorld, iss *Issuer) (string, error) {
			c, err := listset.Compile(listset.ListSet{Owner: "foo", Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
				Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed},
					{Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
					{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed},
					{Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}}})
			if err != nil {
				return "", err
			}
			return iss.Sign(listset.Record{}, c)
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			w := newEpWorld(t)
			wrong, _ := nkeys.CreateOperator()
			u, _ := nkeys.CreateUser()
			other := jwt.NewAccountClaims(w.acct)
			extra := pubOf(newEndpointKey())
			other.SigningKeys.Add(extra)
			other.Revoke(pubOf(u))
			tok, err := other.Encode(wrong)
			if err != nil {
				t.Fatal(err)
			}
			cl := newMemCluster(w.start, "s1")
			cl.unknown = tok
			out, err := write(w, w.issuer(cl))
			if err != nil {
				t.Fatal(err)
			}
			got := decode(t, out)
			if got.Revocations[pubOf(u)] != other.Revocations[pubOf(u)] {
				t.Errorf("the wrong-key copy's revocation was not carried: %v", got.Revocations)
			}
			if got.SigningKeys.Contains(extra) {
				t.Error("the wrong-key copy's signing key was taken")
			}
		})
	}
}

// A lookup that not every server answered stops each write: the silent one may hold a revocation (#2805).
func TestWritesRefuseAShortStoredRead(t *testing.T) {
	w := newEpWorld(t)
	cl := newMemCluster(w.start, "s1")
	iss := w.issuer(cl)
	iss.Servers = 2
	if _, _, err := iss.AddEndpoint(context.Background(), w.template); err == nil || !strings.Contains(err.Error(), "of 2 servers answered") {
		t.Fatalf("err = %v", err)
	}
}

// Revoke pushes nothing when the applied record changes between its read and its push.
func TestRevokeRefusesARecordThatChanged(t *testing.T) {
	w := newEpWorld(t)
	_, moved := w.revokedTwin(t)
	cl := newMemCluster(w.start, "s1")
	cl.onApplied = func(n int, c *memCluster) {
		if n == 3 { // the first two reads are the base and the revocations
			c.mu.Lock()
			defer c.mu.Unlock()
			c.jwts["s1"] = moved
		}
	}
	u, _ := nkeys.CreateUser()
	_, err := w.issuer(cl).Revoke(context.Background(), []string{pubOf(u)})
	if err == nil || !strings.Contains(err.Error(), "changed after it was read") || cl.pushed() != 0 {
		t.Fatalf("err = %v, %d pushes", err, cl.pushed())
	}
}
