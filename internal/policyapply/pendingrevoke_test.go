package policyapply

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
)

// pendingRevokeWorld is the state an interrupted write leaves: generation 2 is pending, and a revocation of K (a delete
// or a reissue that ran meanwhile) reached s1 only. With lose the pending JWT is the target as first signed, so only
// the JWT s1 holds still names K; otherwise the pending JWT carries K too.
func pendingRevokeWorld(t *testing.T, lose bool) (w *world, l *MemLedger, k string) {
	t.Helper()
	w = newWorld(t)
	k = freshUserPub(t)
	withK := w.k.build(t, w.c2, k)
	l = NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	rec2, _, err := listset.Accept(w.rec1(), set2(), []byte("bytes-2"))
	if err != nil {
		t.Fatal(err)
	}
	pending := withK
	if lose {
		pending = w.j2
	}
	if err := l.SetPendingJWT(rec2, pending); err != nil {
		t.Fatal(err)
	}
	w.cluster.set("s1", withK) // the revocation reached s1 only
	return w, l, k
}

func hasRevocation(t *testing.T, tok, key string) bool {
	t.Helper()
	c, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	_, has := c.Revocations[key]
	return has
}

// retryRun is the retry of the pending content; keep says whether its target revokes k.
func retryRun(w *world, l Ledger, k string, keep bool) RunInput {
	in := w.run(l, set2(), "bytes-2")
	if keep {
		in.Signer = SignerFuncs{
			SignFn: func(_ listset.Record, c *listset.Compiled) (string, error) {
				return w.k.build(w.t, c, k), nil
			},
		}
	}
	return in
}

// The JWT stored as the pending JWT keeps K, so a retry whose target lacks K is refused before any push.
func TestPendingKeepsAttemptedFinalJWT(t *testing.T) {
	w, l, k := pendingRevokeWorld(t, false)
	got, err := l.PendingJWT()
	if err != nil || !hasRevocation(t, got, k) {
		t.Fatalf("pending JWT = %q, %v; want the attempted one with the revocation", got, err)
	}
	before := len(w.cluster.pushes)
	_, err = Run(context.Background(), retryRun(w, l, k, false))
	if !errors.Is(err, ErrSignedMismatch) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != before {
		t.Error("a push was made")
	}
}

// The pending JWT does not name K: the JWT s1 holds still revokes K, so the retry is refused before any push.
func TestPendingRetryKeepsRevocationsOnServers(t *testing.T) {
	w, l, k := pendingRevokeWorld(t, true)
	before := len(w.cluster.pushes)
	_, err := Run(context.Background(), retryRun(w, l, k, false))
	if !errors.Is(err, ErrSignedMismatch) || !strings.Contains(err.Error(), "a server holds") {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != before {
		t.Error("a push was made")
	}
}

type failingJWTs struct {
	*fakeCluster
	err error
}

func (f failingJWTs) AccountJWTs(context.Context, string) (map[string]string, error) {
	return nil, f.err
}

type shortRead struct{ *fakeCluster }

func (s shortRead) AccountJWTs(ctx context.Context, a string) (map[string]string, error) {
	m, _ := s.fakeCluster.AccountJWTs(ctx, a)
	delete(m, "s2")
	return m, nil
}

// A failed server read, or a server missing from it, refuses the retry before any push.
func TestPendingRetryFailsClosedOnServerRead(t *testing.T) {
	for name, wrap := range map[string]func(*fakeCluster) Cluster{
		"read fails": func(f *fakeCluster) Cluster { return failingJWTs{f, errors.New("no answer")} },
		"missing":    func(f *fakeCluster) Cluster { return shortRead{f} },
	} {
		t.Run(name, func(t *testing.T) {
			w, l, k := pendingRevokeWorld(t, true)
			before := len(w.cluster.pushes)
			in := retryRun(w, l, k, true)
			in.Cluster = wrap(w.cluster)
			_, err := Run(context.Background(), in)
			if !errors.Is(err, ErrSignedMismatch) {
				t.Fatalf("err = %v", err)
			}
			if len(w.cluster.pushes) != before {
				t.Error("a push was made")
			}
		})
	}
}

// A retry that keeps K proceeds.
func TestPendingRetryThatKeepsRevocationProceeds(t *testing.T) {
	w, l, k := pendingRevokeWorld(t, true)
	before := len(w.cluster.pushes)
	if _, err := Run(context.Background(), retryRun(w, l, k, true)); err != nil {
		t.Fatal(err)
	}
	if len(w.cluster.pushes) == before {
		t.Error("no push was made")
	}
	if got, _ := l.InForceJWT(); !hasRevocation(t, got, k) {
		t.Error("the committed JWT lacks the revocation")
	}
}

// A crash between a revocation and the pending update leaves a ledger with no pending record while s1 holds K revoked:
// a fresh run whose target lacks K is refused before any push, and leaves no pending record.
func TestNoPendingRecordServerRevocationRefusesBeforePush(t *testing.T) {
	w := newWorld(t)
	k := freshUserPub(t)
	w.cluster.set("s1", w.k.build(t, w.c2, k))
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	before := len(w.cluster.pushes)
	_, err := Run(context.Background(), retryRun(w, l, k, false))
	if !errors.Is(err, ErrSignedMismatch) || !strings.Contains(err.Error(), "a server holds") {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != before {
		t.Error("a push was made")
	}
	if _, has, _ := l.Pending(); has {
		t.Error("a pre-push refusal left a pending record")
	}
	// The same state with a target that keeps K proceeds.
	if _, err := Run(context.Background(), retryRun(w, l, k, true)); err != nil {
		t.Fatal(err)
	}
}

// A normal first run with no prior state proceeds and commits, clearing the pending record.
func TestFirstRunWithoutPriorStateProceeds(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	if _, err := Run(context.Background(), w.run(l, set2(), "bytes-2")); err != nil {
		t.Fatal(err)
	}
	if _, has, _ := l.Pending(); has {
		t.Error("pending after a commit")
	}
}

// panicPush is a cluster whose push finds the pending record and then crashes.
type panicPush struct {
	*fakeCluster
	l *MemLedger
	t *testing.T
}

func (p panicPush) Push(context.Context, string, []string) ([]apply.ServerAck, error) {
	if _, has, _ := p.l.Pending(); !has {
		p.t.Error("no pending record when the push started")
	}
	panic("crash")
}

// The pending record exists, with the target, before the first push, even if the push crashes.
func TestPendingRecordedBeforeFirstPush(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.Cluster = panicPush{w.cluster, l, t}
	func() {
		defer func() { _ = recover() }()
		_, _ = Run(context.Background(), in)
	}()
	if _, has, _ := l.Pending(); !has {
		t.Fatal("no pending record after the crash")
	}
	if j, err := l.PendingJWT(); err != nil || j == "" {
		t.Errorf("pending JWT = %q, %v; want the target", j, err)
	}
}

// A fence refusal at "push" leaves no pending record.
func TestFenceRefusalAtPushLeavesNoPending(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.BeforeWrite = func(context.Context, string) error { return errors.New("lease lost") }
	if _, err := Run(context.Background(), in); err == nil {
		t.Fatal("want an error")
	}
	if _, has, _ := l.Pending(); has {
		t.Error("a fence refusal left a pending record")
	}
}
