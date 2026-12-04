package policyapply

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy"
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

// afterPushRevoking is an AfterPush that revokes extra by pushing final (the account JWT with the revocation) to every
// server and reporting it.
func afterPushRevoking(w *world, extra, final string) func(context.Context) (map[string][]string, []string, string, error) {
	return func(ctx context.Context) (map[string][]string, []string, string, error) {
		_, _ = w.cluster.Push(ctx, final, w.servers)
		return map[string][]string{"": {extra}}, nil, final, nil
	}
}

// The JWT stored at commit is the one AfterPush left on the servers, with its revocation, not the target as first signed.
func TestCommitStoresFinalJWTWithRevocations(t *testing.T) {
	w := newWorld(t)
	extra := freshUserPub(t)
	final := w.k.build(t, w.c2, w.k.revoked, extra)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.AfterPush = afterPushRevoking(w, extra, final)
	st, err := Run(context.Background(), in)
	if err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	got, err := l.InForceJWT()
	if err != nil || got != final {
		t.Fatalf("stored JWT = %q, %v; want the final JWT", got, err)
	}
	c, err := jwt.DecodeAccountClaims(got)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := c.Revocations[extra]; !has {
		t.Error("the stored JWT does not revoke the key AfterPush revoked")
	}
}

// A later generation is built on the stored final JWT, so the next generation keeps the revocation.
func TestLaterBaseCarriesRevocation(t *testing.T) {
	w := newWorld(t)
	extra := freshUserPub(t)
	final := w.k.build(t, w.c2, w.k.revoked, extra)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.AfterPush = afterPushRevoking(w, extra, final)
	if _, err := Run(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	prev, err := l.InForceJWT()
	if err != nil {
		t.Fatal(err)
	}
	c, err := jwt.DecodeAccountClaims(prev)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := c.Revocations[extra]; !has {
		t.Fatalf("the stored JWT would lack the revocation of %s", extra)
	}
}

// A Revoker whose JWT lacks the revocation is not committed: the generation is pending.
func TestFinalJWTMissingRevocationIsNotCommitted(t *testing.T) {
	w := newWorld(t)
	extra := freshUserPub(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.AfterPush = afterPushRevoking(w, extra, w.k.build(t, w.c2, w.k.revoked)) // lacks extra
	if _, err := Run(context.Background(), in); !errors.Is(err, ErrSignedMismatch) {
		t.Fatalf("err = %v", err)
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("committed generation %d", rec.Generation)
	}
	if _, has, _ := l.Pending(); !has {
		t.Error("not pending")
	}
}

// AfterPush that revokes keys but returns no final JWT is not committed: tok would lack the revocations.
func TestRevokedKeysWithoutFinalJWTIsNotCommitted(t *testing.T) {
	w := newWorld(t)
	extra := freshUserPub(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.AfterPush = afterPushRevoking(w, extra, "")
	_, err := Run(context.Background(), in)
	if !errors.Is(err, ErrSignedMismatch) || !strings.Contains(err.Error(), "no final account JWT") {
		t.Fatalf("err = %v", err)
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("committed generation %d", rec.Generation)
	}
	if got, _ := l.InForceJWT(); got != w.j1 {
		t.Error("the stored JWT changed")
	}
	if _, has, _ := l.Pending(); !has {
		t.Error("not pending")
	}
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
				tok := w.k.build(t, c, w.k.revoked)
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

// The final JWT after AfterPush is held to the same rule; a ledger with a generation in force and no stored JWT fails closed.
func TestRunKeepsInForceRevocationsFinalAndFailClosed(t *testing.T) {
	w := newWorld(t)
	old := freshUserPub(t)
	j1 := revokedAt(t, w.k, w.j1, old, 2_000_000_000)
	in := w.run(NewMemLedgerWith(w.rec1(), InForceDetail{JWT: j1}), set2(), "bytes-2")
	in.Signer = withSign(in.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) {
		return revokedAt(t, w.k, w.k.build(t, c, w.k.revoked), old, 2_000_000_000), nil
	})
	in.AfterPush = func(context.Context) (map[string][]string, []string, string, error) {
		return nil, nil, w.k.build(t, w.c2, w.k.revoked), nil // drops old
	}
	if _, err := Run(context.Background(), in); !errors.Is(err, ErrSignedMismatch) {
		t.Fatalf("final JWT: err = %v", err)
	}

	w = newWorld(t)
	in = w.run(NewMemLedgerWith(w.rec1(), InForceDetail{}), set2(), "bytes-2")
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
	for _, tpl := range c.Templates {
		sc := jwt.NewUserScope()
		sc.Key = k.signers[tpl.Group]
		sc.Role = tpl.Group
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

// A retry of a pending generation keeps the revocations the earlier attempt pushed: a target that lacks one, or lowers
// its time, is refused before any push.
func TestRetryOfPendingKeepsEarlierRevocations(t *testing.T) {
	w := newWorld(t)
	extra := freshUserPub(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	signAt := func(at map[string]int64) func(listset.Record, *listset.Compiled) (string, error) {
		return func(_ listset.Record, c *listset.Compiled) (string, error) { return w.k.buildAt(t, c, at), nil }
	}
	final := w.k.buildAt(t, w.c2, map[string]int64{w.k.revoked: 1000, extra: 2000})
	in := w.run(l, set2(), "bytes-2")
	in.Signer = withSign(in.Signer, signAt(map[string]int64{w.k.revoked: 1000}))
	in.AfterPush = func(context.Context) (map[string][]string, []string, string, error) {
		return map[string][]string{"": {extra}}, nil, final, errors.New("rotation interrupted")
	}
	if _, err := Run(context.Background(), in); err == nil {
		t.Fatal("first attempt succeeded")
	}
	if pj, _ := l.PendingJWT(); pj != final {
		t.Fatalf("pending JWT = %q, want the final JWT", pj)
	}
	pushes := len(w.cluster.pushes)
	for name, at := range map[string]map[string]int64{
		"lacks K":  {w.k.revoked: 1000},
		"lowers K": {w.k.revoked: 1000, extra: 1999},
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
	retry.Signer = withSign(retry.Signer, signAt(map[string]int64{w.k.revoked: 1000, extra: 2000}))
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

// The final JWT from AfterPush is held to the size limit as the target is.
func TestFinalJWTSizeLimit(t *testing.T) {
	w := newWorld(t)
	big := strings.Repeat("a", policy.AccountJWTLimit+1)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.AfterPush = func(context.Context) (map[string][]string, []string, string, error) { return nil, nil, big, nil }
	if _, err := Run(context.Background(), in); !errors.Is(err, ErrAccountJWTTooLarge) || slices.Contains(w.cluster.pushes, big) {
		t.Fatalf("final: err = %v", err)
	}
	if g, _ := l.InForce(); g.Generation != 1 {
		t.Fatalf("committed generation %d", g.Generation)
	}
	if _, ok, _ := l.Pending(); !ok {
		t.Error("not pending")
	}
}
