package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/store"
)

func userPublic(t *testing.T) string {
	t.Helper()
	u, err := nkeys.CreateUser()
	must(t, err)
	p, err := u.PublicKey()
	must(t, err)
	return p
}

func accountPublic(t *testing.T) string {
	t.Helper()
	a, err := nkeys.CreateAccount()
	must(t, err)
	p, err := a.PublicKey()
	must(t, err)
	return p
}

// A create builds on the account record the servers hold only when it still has the scopes of the endpoints in force
// and the revocations of the user keys mash issued. What mash does not manage may differ (#2658).
func TestCreateEndpointChecksTheRecordItBuildsOn(t *testing.T) {
	const a, b = "acme.dev.a", "acme.ops.b"
	for _, tc := range []struct {
		name string
		// edit changes the servers' record; keyA is the scoped key of a in it, other another owner's scoped key, gone the
		// revoked user key of an endpoint mash deleted.
		edit func(t *testing.T, c *jwt.AccountClaims, keyA, other, gone string)
		// later is a user key mash revoked after the commit: the issue record says so, the servers' record does not.
		later bool
		want  string // "" when the create goes through
	}{
		{name: "unchanged", edit: func(*testing.T, *jwt.AccountClaims, string, string, string) {}},
		{name: "another tenant", edit: func(t *testing.T, c *jwt.AccountClaims, _, other, _ string) {
			sc, _ := c.SigningKeys.GetScope(other)
			sc.(*jwt.UserScope).Template.Permissions.Pub.Allow.Add("theirs.>")
			c.SigningKeys.Add(accountPublic(t))
			more := jwt.NewUserScope()
			more.Key, more.Role = accountPublic(t), "other.dev.x"
			c.SigningKeys.AddScopedSigner(more)
			c.Limits.Conn = 99
			c.Revoke(userPublic(t))
		}},
		{name: "a foreign key under an endpoint's role, removed", edit: func(_ *testing.T, c *jwt.AccountClaims, _, _, _ string) {
			for _, k := range c.SigningKeys.Keys() {
				if sc, _ := c.SigningKeys.GetScope(k); sc.(*jwt.UserScope).Template.Pub.Allow.Contains("foreign") {
					delete(c.SigningKeys, k)
				}
			}
		}},
		{name: "scope differs", want: a + ": its scoped key has other settings",
			edit: func(_ *testing.T, c *jwt.AccountClaims, keyA, _, _ string) {
				sc, _ := c.SigningKeys.GetScope(keyA)
				sc.(*jwt.UserScope).Template.Permissions.Pub.Allow.Add("wider.>")
			}},
		{name: "scope missing", want: a + ": its scoped key is missing",
			edit: func(_ *testing.T, c *jwt.AccountClaims, keyA, _, _ string) { delete(c.SigningKeys, keyA) }},
		{name: "another tenant removes its own revocation", edit: func(_ *testing.T, c *jwt.AccountClaims, _, _, gone string) {
			for u := range c.Revocations {
				if u != gone {
					delete(c.Revocations, u)
				}
			}
		}},
		{name: "a revocation since the commit is gone", want: "the revocation is gone or dated earlier", later: true,
			edit: func(*testing.T, *jwt.AccountClaims, string, string, string) {}},
		{name: "revocation gone", want: "the revocation is gone or dated earlier",
			edit: func(_ *testing.T, c *jwt.AccountClaims, _, _, gone string) { delete(c.Revocations, gone) }},
		{name: "revocation earlier", want: "the revocation is gone or dated earlier",
			edit: func(_ *testing.T, c *jwt.AccountClaims, _, _, gone string) { c.Revocations[gone]-- }},
	} {
		for _, rerun := range []bool{false, true} {
			name, sender := tc.name, "acme.dev.c"
			if rerun {
				name, sender = name+", rerun", b
			}
			t.Run(name, func(t *testing.T) {
				w := newCreateWorld(t, true)
				committed, err := jwt.DecodeAccountClaims(w.keyedToken(t, a, b))
				must(t, err)
				scoped := func(role string) string {
					s := jwt.NewUserScope()
					s.Key, s.Role = accountPublic(t), role
					committed.SigningKeys.AddScopedSigner(s)
					return s.Key
				}
				other, gone := scoped("other.ops.z"), userPublic(t)
				foreign := jwt.NewUserScope()
				foreign.Key, foreign.Role = accountPublic(t), a
				foreign.Template.Pub.Allow.Add("foreign")
				committed.SigningKeys.AddScopedSigner(foreign)
				committed.RevokeAt(gone, time.Unix(1000, 0))
				theirs := userPublic(t)
				committed.RevokeAt(theirs, time.Unix(1000, 0))
				// mash's own keys: a deleted endpoint's, one it has not revoked, and maybe one revoked since the commit.
				w.issued.recs = []store.Issued{
					{PublicKey: gone, Address: "acme.dev.old", RevokedAt: "1970-01-01T00:16:40Z"},
					{PublicKey: userPublic(t), Address: a},
				}
				if tc.later {
					w.issued.recs = append(w.issued.recs, store.Issued{PublicKey: userPublic(t), RevokedAt: "1970-01-01T00:33:20Z"})
				}
				sign := func(c *jwt.AccountClaims) string {
					tok, err := c.Encode(w.op)
					must(t, err)
					return tok
				}
				tok := sign(committed)
				w.commit(tok)
				kp, err := w.keys.EndpointKey(a, false)
				must(t, err)
				keyA, err := kp.PublicKey()
				must(t, err)
				held, err := jwt.DecodeAccountClaims(tok)
				must(t, err)
				tc.edit(t, held, keyA, other, gone)
				now := sign(held)
				pushed := now
				if !rerun { // the expected addition
					kp, err := w.keys.EndpointKey(sender, true)
					must(t, err)
					s := jwt.NewUserScope()
					s.Key, _ = kp.PublicKey()
					s.Role = sender
					held.SigningKeys.AddScopedSigner(s)
					pushed = sign(held)
				}
				w.adder.tok, w.adder.from, w.adder.done = pushed, now, rerun
				w.cl = newFakeCluster(now, "s1", "s2")
				w.d.Cluster = w.cl
				finished := 0
				_, err = createEndpoint(context.Background(), w.d, sender, w.rec.Generation, func(context.Context, CreateEndpointResult) error {
					finished++
					return nil
				})
				if tc.want == "" {
					if err != nil || finished != 1 {
						t.Fatalf("err = %v, finished %d", err, finished)
					}
					return
				}
				var re *CreateRecordError
				if !errors.As(err, &re) || !strings.Contains(strings.Join(re.Differs, "\n"), tc.want) {
					t.Fatalf("err = %v", err)
				}
				if finished != 0 || w.cl.pushes != 0 || w.ledger.replaced != 0 {
					t.Errorf("finished %d, pushes %d, replaced %d", finished, w.cl.pushes, w.ledger.replaced)
				}
				if got, _ := w.ledger.InForceJWT(); got != tok {
					t.Error("the committed record changed")
				}
			})
		}
	}
}

// An issue record that cannot be read is refused: mash cannot tell which revocations are its own.
func TestCreateEndpointWantsTheIssueRecord(t *testing.T) {
	w := newCreateWorld(t, true)
	w.issued.err = errors.New("no answer")
	_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil)
	if err == nil || !strings.Contains(err.Error(), "read the issue record") || w.cl.pushes != 0 {
		t.Fatalf("err = %v, pushes %d", err, w.cl.pushes)
	}
}

// An issue record that does not exist is refused too.
func TestCreateEndpointRefusesAnAbsentIssueRecord(t *testing.T) {
	w := newCreateWorld(t, true)
	w.issued.absent = true
	_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil)
	if err == nil || !strings.Contains(err.Error(), "does not exist") || w.cl.pushes != 0 || w.ledger.replaced != 0 {
		t.Fatalf("err = %v, pushes %d, replaced %d", err, w.cl.pushes, w.ledger.replaced)
	}
}

// A committed record that cannot be read is refused: there is nothing to check against.
func TestCreateEndpointWantsACommittedRecord(t *testing.T) {
	w := newCreateWorld(t, true)
	w.d.Ledger = policyapply.NewMemLedgerWith(w.rec, policyapply.InForceDetail{ListSet: &w.ls, Received: w.rcv})
	if _, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil); err == nil || w.cl.pushes != 0 {
		t.Fatalf("err = %v, pushes %d", err, w.cl.pushes)
	}
}
