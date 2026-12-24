package policyserve

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// writes are the three policy writes of an account record.
var writes = map[string]func(w *epWorld, iss *Issuer) (string, error){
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

// A stored copy that an unaccepted key signed gives its revocations to every record a write signs, and nothing else
// (#2805).
func TestWritesCarryRevocationsOfAWrongKeyCopy(t *testing.T) {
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

// quietCluster is a memCluster of two servers of which one does not answer everything.
type quietCluster struct {
	*memCluster
	oneStored bool // only one stored copy comes back
	otherID   bool // the second applied reply is from a server the set does not list, and s2 is silent
}

func (c quietCluster) LookupAll(ctx context.Context, a string, n int) ([]string, error) {
	toks, err := c.memCluster.LookupAll(ctx, a, n)
	if c.oneStored && err == nil {
		toks = toks[:1]
	}
	return toks, err
}

func (c quietCluster) AppliedAll(ctx context.Context, a string) (map[string]apply.Applied, error) {
	out, err := c.memCluster.AppliedAll(ctx, a)
	if c.otherID && err == nil {
		out["x"] = out["s2"]
		delete(out, "s2")
	}
	return out, err
}

// A read of the copies that a server of the set did not answer stops each write: the silent one may hold a revocation
// (#2805).
func TestWritesRefuseAShortStoredRead(t *testing.T) {
	cases := map[string]struct {
		quiet quietCluster
		want  string
	}{
		"one stored copy of two":       {quietCluster{oneStored: true}, "only 1 of 2 servers answered the account lookup"},
		"another answers, s2 does not": {quietCluster{otherID: true}, "server s2 did not answer"},
	}
	for why, tc := range cases {
		for name, write := range writes {
			t.Run(why+"/"+name, func(t *testing.T) {
				w := newEpWorld(t)
				cl := tc.quiet
				cl.memCluster = newMemCluster(w.start, "s1", "s2")
				iss := w.issuer(cl.memCluster)
				iss.Resolver, iss.Servers = cl, 2
				_, err := write(w, iss)
				if err == nil || !strings.Contains(err.Error(), tc.want) || cl.pushed() != 0 {
					t.Fatalf("err = %v, %d pushes", err, cl.pushed())
				}
			})
		}
	}
}

// Revoke pushes nothing when the applied record changes between its read and its push.
func TestRevokeRefusesARecordThatChanged(t *testing.T) {
	w := newEpWorld(t)
	_, moved := w.revokedTwin(t)
	cl := newMemCluster(w.start, "s1")
	cl.onServers = func(n int, c *memCluster) {
		if n == 3 { // 1 is the first read, 2 the set to push to, 3 the read before the push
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

// lateCopy is a memCluster in which one more stored copy, tok, is there from the nth lookup on.
type lateCopy struct {
	*memCluster
	from, lookups int
	tok           string
}

func (c *lateCopy) LookupAll(ctx context.Context, a string, n int) ([]string, error) {
	c.mu.Lock()
	if c.lookups++; c.lookups == c.from {
		c.unknown = c.tok
	}
	c.mu.Unlock()
	return c.memCluster.LookupAll(ctx, a, n)
}

// A stored copy that gains a revocation after the record was built, and before it is pushed, keeps it: the pushed record
// carries it. A create, a delete and a reissue build the record again; a revoke refuses, and its next run carries it
// (#2903).
func TestWritesKeepARevocationThatCameAfterTheFirstRead(t *testing.T) {
	ctx, at := context.Background(), time.Now()
	u, _ := nkeys.CreateUser()
	user := pubOf(u)
	for _, c := range []struct {
		name  string
		from  int // the lookup of the read before the push
		write func(w *epWorld, cl *memCluster, iss *Issuer) error
	}{
		{"create", 2, func(w *epWorld, cl *memCluster, iss *Issuer) error {
			_, err := policyapply.WriteEndpoint(ctx, w.input(cl, iss))
			return err
		}},
		{"delete", 1, func(w *epWorld, cl *memCluster, iss *Issuer) error {
			_, err := policyapply.DeleteEndpoint(ctx, policyapply.DeleteEndpointInput{Cluster: cl, Issuer: iss, Sender: "foo.c.x",
				User: user, At: at, Owner: "foo", Account: w.acct, Trust: w.trust, Servers: 2})
			return err
		}},
		{"reissue", 1, func(w *epWorld, cl *memCluster, iss *Issuer) error {
			_, err := policyapply.RevokeEndpointUsers(ctx, policyapply.RevokeUsersInput{Cluster: cl, Issuer: iss, Sender: "foo.c.x",
				Users: []string{user}, At: at, Owner: "foo", Account: w.acct, Trust: w.trust, Servers: 2})
			return err
		}},
		{"revoke", 2, func(_ *epWorld, cl *memCluster, iss *Issuer) error {
			_, err := iss.Revoke(ctx, []string{user})
			var lost *policyapply.LostRevocationError
			if !errors.As(err, &lost) || cl.pushed() != 0 {
				return fmt.Errorf("the first run: err %v, %d pushes", err, cl.pushed())
			}
			_, err = iss.Revoke(ctx, []string{user})
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newEpWorld(t)
			wrong, _ := nkeys.CreateOperator()
			other := jwt.NewAccountClaims(w.acct)
			k, _ := nkeys.CreateUser()
			late := pubOf(k)
			other.Revoke(late)
			tok, err := other.Encode(wrong)
			if err != nil {
				t.Fatal(err)
			}
			cl := &lateCopy{memCluster: newMemCluster(w.start, "s1", "s2"), from: c.from, tok: tok}
			iss := w.issuer(cl.memCluster)
			iss.Resolver = cl
			if err := c.write(w, cl.memCluster, iss); err != nil {
				t.Fatal(err)
			}
			if cl.lookups < c.from || len(cl.pushes) != 1 {
				t.Fatalf("%d lookups, %d pushes", cl.lookups, len(cl.pushes))
			}
			if got := decode(t, cl.pushes[0]).Revocations[late]; got != other.Revocations[late] {
				t.Errorf("the pushed record revokes the key at %d, the copy at %d", got, other.Revocations[late])
			}
		})
	}
}
