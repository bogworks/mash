package policyapply

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
)

func freshUserPub(t *testing.T) string {
	t.Helper()
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	return pub
}

// revokedAt re-encodes tok with the revocation of key at unix time at.
func revokedAt(t *testing.T, k keys, tok, key string, at int64) string {
	t.Helper()
	c, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if c.Revocations == nil {
		c.Revocations = jwt.RevocationList{}
	}
	c.Revocations[key] = at
	out, err := c.Encode(k.acct)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A target JWT must keep every revocation of the JWT in force, each at a time no earlier: it is refused before any
// push otherwise (a revocation is never lowered or removed).
func TestRunKeepsInForceRevocations(t *testing.T) {
	const at = 2_000_000_000
	for _, tc := range []struct {
		name string
		at   int64 // the time of the target's revocation; 0 means not revoked
		ok   bool
	}{
		{"missing", 0, false},
		{"lowered", at - 1, false},
		{"same time", at, true},
		{"later", at + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			old := freshUserPub(t)
			j1 := revokedAt(t, w.k, w.j1, old, at)
			l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: j1})
			in := w.run(l, set2(), "bytes-2")
			in.Signer = withSign(in.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) {
				tok := w.k.build(t, c)
				if tc.at != 0 {
					tok = revokedAt(t, w.k, tok, old, tc.at)
				}
				return tok, nil
			})
			pushes := len(w.cluster.pushes)
			st, err := Run(context.Background(), in)
			if tc.ok {
				if err != nil || st.State != StateApplied {
					t.Fatalf("%+v %v", st, err)
				}
				return
			}
			if !errors.Is(err, ErrSignedMismatch) || !strings.Contains(err.Error(), old) {
				t.Fatalf("err = %v, want ErrSignedMismatch naming %s", err, old)
			}
			if len(w.cluster.pushes) != pushes {
				t.Errorf("pushed %d -> %d", pushes, len(w.cluster.pushes))
			}
		})
	}
}

// A ledger with a generation in force and no stored JWT fails closed: the revocations in force cannot be kept.
func TestRunKeepsInForceRevocationsFailClosed(t *testing.T) {
	w := newWorld(t)
	in := w.run(NewMemLedgerWith(w.rec1(), InForceDetail{}), set2(), "bytes-2")
	pushes := len(w.cluster.pushes)
	if _, err := Run(context.Background(), in); !errors.Is(err, ErrSignedMismatch) {
		t.Fatalf("no stored JWT: err = %v", err)
	}
	if len(w.cluster.pushes) != pushes {
		t.Error("pushed with no stored JWT")
	}
}

// buildAt is build with the revocation time of each key given.
func (k keys) buildAt(t *testing.T, c *listset.Compiled, at map[string]int64) string {
	t.Helper()
	claims := jwt.NewAccountClaims(k.acctPub)
	for _, tpl := range c.Endpoints {
		sc := jwt.NewUserScope()
		sc.Key = k.signerOf(tpl.Sender)
		sc.Role = tpl.Sender
		sc.Template.Permissions = tpl.Permissions
		claims.SigningKeys.AddScopedSigner(sc)
	}
	claims.Revocations = jwt.RevocationList{}
	for key, ts := range at {
		claims.Revocations[key] = ts
	}
	tok, err := claims.Encode(k.acct)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// A retry of a pending generation keeps the revocations in the JWT stored with the pending record: a target that lacks
// one, or lowers its time, is refused before any push.
func TestRetryOfPendingKeepsEarlierRevocations(t *testing.T) {
	w := newWorld(t)
	extra := freshUserPub(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	signAt := func(at map[string]int64) func(listset.Record, *listset.Compiled) (string, error) {
		return func(_ listset.Record, c *listset.Compiled) (string, error) { return w.k.buildAt(t, c, at), nil }
	}
	rec2, _, err := listset.Accept(w.rec1(), set2(), []byte("bytes-2"))
	if err != nil {
		t.Fatal(err)
	}
	// An earlier attempt left generation 2 pending with a JWT that also revokes extra.
	pending := w.k.buildAt(t, w.c2, map[string]int64{extra: 2000})
	if err := l.SetPendingJWT(rec2, pending); err != nil {
		t.Fatal(err)
	}
	pushes := len(w.cluster.pushes)
	for name, at := range map[string]map[string]int64{
		"lacks K":  {},
		"lowers K": {extra: 1999},
	} {
		retry := w.run(l, set2(), "bytes-2")
		retry.Signer = withSign(retry.Signer, signAt(at))
		if _, err := Run(context.Background(), retry); !errors.Is(err, ErrSignedMismatch) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if len(w.cluster.pushes) != pushes {
			t.Fatalf("%s: pushed before refusing", name)
		}
	}
	retry := w.run(l, set2(), "bytes-2")
	retry.Signer = withSign(retry.Signer, signAt(map[string]int64{extra: 2000}))
	if _, err := Run(context.Background(), retry); err != nil {
		t.Fatal(err)
	}
	if len(w.cluster.pushes) == pushes {
		t.Fatal("the retry with K kept did not push")
	}
	if pj, _ := l.PendingJWT(); pj != "" {
		t.Errorf("pending JWT left after the commit: %q", pj)
	}
}
