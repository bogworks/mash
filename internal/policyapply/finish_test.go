package policyapply

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// pendingAfterFailedApply applies set2 with s2 refusing the push, so generation 2 is pending with its list set stored.
func pendingAfterFailedApply(t *testing.T) (*world, *MemLedger, ApplyDeps) {
	t.Helper()
	w, l, deps := applyWorld(t)
	w.cluster.failPush["s2"] = true
	if _, err := Apply(context.Background(), applyReq(), deps); !errors.Is(err, ErrPending) {
		t.Fatalf("setup: err = %v", err)
	}
	delete(w.cluster.failPush, "s2")
	return w, l, deps
}

// The pending generation is finished without its file: the list set and bytes come from the ledger.
func TestFinishWithoutFile(t *testing.T) {
	w, l, deps := pendingAfterFailedApply(t)
	pendRec, _, _ := l.Pending()
	_, pendRcv, _, _ := l.PendingListSet()
	st, err := Finish(context.Background(), FinishRequest{}, deps)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateApplied || !st.InForce || st.Generation != 2 {
		t.Fatalf("%+v", st)
	}
	rec, _ := l.InForce()
	if rec != pendRec {
		t.Errorf("in force %+v, want the pending record %+v", rec, pendRec)
	}
	if _, ok, _ := l.Pending(); ok {
		t.Error("still pending after the finish")
	}
	if ls, ok, _ := l.InForceListSet(); !ok || ls.Base != 1 {
		t.Errorf("in-force list set = %+v %v", ls, ok)
	}
	if got, err := l.InForceReceived(); err != nil || !bytes.Equal(got, pendRcv) || len(got) == 0 {
		t.Errorf("in-force received after finish = %q, %v; want the pending bytes %q", got, err, pendRcv)
	}
	noOlderPush(t, w)
}

// Finish bound to the pending record its caller built deps for proceeds when the ledger still holds it.
func TestFinishBoundToSamePending(t *testing.T) {
	_, l, deps := pendingAfterFailedApply(t)
	pendRec, _, _ := l.Pending()
	st, err := Finish(context.Background(), FinishRequest{Pending: &pendRec}, deps)
	if err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
}

// Finish bound to another pending record refuses with ErrPendingChanged and pushes nothing.
func TestFinishPendingChangedRefused(t *testing.T) {
	w, l, deps := pendingAfterFailedApply(t)
	before := len(w.cluster.pushes)
	pendRec, _, _ := l.Pending()
	other := pendRec
	other.Received[0] ^= 0xff
	if _, err := Finish(context.Background(), FinishRequest{Pending: &other}, deps); !errors.Is(err, ErrPendingChanged) {
		t.Fatalf("err = %v", err)
	}
	other = pendRec
	other.Generation++
	if _, err := Finish(context.Background(), FinishRequest{Pending: &other}, deps); !errors.Is(err, ErrPendingChanged) {
		t.Fatalf("generation: err = %v", err)
	}
	if len(w.cluster.pushes) != before {
		t.Errorf("pushes grew by %d", len(w.cluster.pushes)-before)
	}
	if _, ok, _ := l.Pending(); !ok {
		t.Error("pending was cleared")
	}
}

func TestFinishNothingPending(t *testing.T) {
	_, _, deps := applyWorld(t)
	_, err := Finish(context.Background(), FinishRequest{}, deps)
	if !errors.Is(err, ErrNothingPending) {
		t.Fatalf("err = %v", err)
	}
}

// A pending record that is not the generation after the one in force is a leftover, not something to finish.
func TestFinishStalePendingIsNothing(t *testing.T) {
	_, l, deps := applyWorld(t)
	if err := l.SetPendingDetail(testRecord(5), "jwt", set2(), []byte("bytes-2")); err != nil {
		t.Fatal(err)
	}
	if _, err := Finish(context.Background(), FinishRequest{}, deps); !errors.Is(err, ErrNothingPending) {
		t.Fatalf("err = %v", err)
	}
}

// A pending value written before the list set was kept is refused with a plain error and nothing is pushed.
func TestFinishPendingWithoutStoredListSetRefused(t *testing.T) {
	w, l, deps := applyWorld(t)
	rec2, _, err := listset.Accept(w.rec1(), set2(), []byte("bytes-2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SetPendingJWT(rec2, w.j2); err != nil {
		t.Fatal(err)
	}
	_, err = Finish(context.Background(), FinishRequest{}, deps)
	if !errors.Is(err, ErrPendingNotStored) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Errorf("pushes = %d", len(w.cluster.pushes))
	}
	if _, ok, _ := l.Pending(); !ok {
		t.Error("the pending record was cleared")
	}
}

// The JWT stored with the pending generation is never pushed again: the finish signs and pushes a new one.
func TestFinishDoesNotRepushStoredJWT(t *testing.T) {
	w, l, deps := pendingAfterFailedApply(t)
	stored, err := l.PendingJWT()
	if err != nil || stored == "" {
		t.Fatalf("stored pending JWT %q, %v", stored, err)
	}
	before := len(w.cluster.pushes)
	k := freshUserPub(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) {
		return w.k.build(t, c, k), nil // differs from the stored one by a revocation
	})
	if _, err := Finish(context.Background(), FinishRequest{}, deps); err != nil {
		t.Fatal(err)
	}
	if len(w.cluster.pushes) == before {
		t.Fatal("nothing was pushed")
	}
	for _, p := range w.cluster.pushes[before:] {
		if p == stored {
			t.Fatal("the stored pending JWT was pushed again")
		}
	}
}

// Finish with DryRun plans and pushes nothing; the generation stays pending.
func TestFinishDryRun(t *testing.T) {
	w, l, deps := pendingAfterFailedApply(t)
	before := len(w.cluster.pushes)
	planned := false
	st, err := Finish(context.Background(), FinishRequest{DryRun: true, OnPlan: func(listset.Plan) { planned = true }}, deps)
	if err != nil || st.State != StateDryRun || !planned {
		t.Fatalf("%+v %v planned=%v", st, err, planned)
	}
	if len(w.cluster.pushes) != before {
		t.Error("a push was made")
	}
	if _, ok, _ := l.Pending(); !ok {
		t.Error("pending was cleared")
	}
}

// ClearPending drops the stored list set and bytes with the record.
func TestMemLedgerClearPendingDropsListSet(t *testing.T) {
	l := NewMemLedger(listset.Record{})
	if err := l.SetPendingDetail(testRecord(1), "j", set1(), []byte("b")); err != nil {
		t.Fatal(err)
	}
	if _, rcv, ok, _ := l.PendingListSet(); !ok || string(rcv) != "b" {
		t.Fatalf("stored: %q %v", rcv, ok)
	}
	if err := l.ClearPending(); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := l.PendingListSet(); ok {
		t.Error("list set kept after ClearPending")
	}
}

// lockHookLedger runs hook when the lease is taken, before the lock is returned: it stands for a concurrent apply
// that changes the pending record after the caller's read and before the run's lease.
type lockHookLedger struct {
	*MemLedger
	hook func()
}

func (l *lockHookLedger) Lock(ctx context.Context) (func(), error) {
	unlock, err := l.MemLedger.Lock(ctx)
	if err == nil && l.hook != nil {
		l.hook()
	}
	return unlock, err
}

// A concurrent apply replaces the pending record (same generation and content, another submission) after Finish's
// early check: the check under the lease refuses, nothing is pushed and the newer record stays pending.
func TestFinishPendingReplacedUnderLeaseRefused(t *testing.T) {
	w, l, deps := pendingAfterFailedApply(t)
	before := len(w.cluster.pushes)
	old, _, _ := l.Pending()
	newer := old
	newer.Received[0] ^= 0xff
	ll := &lockHookLedger{MemLedger: l}
	ll.hook = func() {
		ls, rcv, _, _ := l.PendingListSet()
		if err := l.SetPendingDetail(newer, "jwt", ls, rcv); err != nil {
			t.Error(err)
		}
	}
	deps.Ledger = ll
	_, err := Finish(context.Background(), FinishRequest{Pending: &old}, deps)
	if !errors.Is(err, ErrPendingChanged) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != before {
		t.Errorf("pushes grew by %d", len(w.cluster.pushes)-before)
	}
	if got, ok, _ := l.Pending(); !ok || got != newer {
		t.Errorf("pending = %+v %v, want the newer record", got, ok)
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("in force generation %d", rec.Generation)
	}
}

// The same with no Pending in the request: Finish binds to the record it loaded.
func TestFinishPendingReplacedUnderLeaseRefusedUnbound(t *testing.T) {
	w, l, deps := pendingAfterFailedApply(t)
	before := len(w.cluster.pushes)
	old, _, _ := l.Pending()
	newer := old
	newer.Received[0] ^= 0xff
	ll := &lockHookLedger{MemLedger: l}
	ll.hook = func() {
		ls, rcv, _, _ := l.PendingListSet()
		_ = l.SetPendingDetail(newer, "jwt", ls, rcv)
	}
	deps.Ledger = ll
	if _, err := Finish(context.Background(), FinishRequest{}, deps); !errors.Is(err, ErrPendingChanged) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != before {
		t.Errorf("pushes grew by %d", len(w.cluster.pushes)-before)
	}
}

// The pending record is cleared under the lease: refused, nothing pushed.
func TestFinishPendingClearedUnderLeaseRefused(t *testing.T) {
	w, l, deps := pendingAfterFailedApply(t)
	before := len(w.cluster.pushes)
	old, _, _ := l.Pending()
	ll := &lockHookLedger{MemLedger: l, hook: func() { _ = l.ClearPending() }}
	deps.Ledger = ll
	_, err := Finish(context.Background(), FinishRequest{Pending: &old}, deps)
	if !errors.Is(err, ErrPendingChanged) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != before {
		t.Errorf("pushes grew by %d", len(w.cluster.pushes)-before)
	}
}

// No concurrent change: a lock wrapper that changes nothing leaves Finish as it was.
func TestFinishUnderLeaseNoChangeSucceeds(t *testing.T) {
	_, l, deps := pendingAfterFailedApply(t)
	old, _, _ := l.Pending()
	deps.Ledger = &lockHookLedger{MemLedger: l}
	st, err := Finish(context.Background(), FinishRequest{Pending: &old}, deps)
	if err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
}

// Run with ExpectPending set to another record refuses before any push; nil leaves the behaviour unchanged.
func TestRunExpectPending(t *testing.T) {
	w, l, deps := pendingAfterFailedApply(t)
	before := len(w.cluster.pushes)
	pend, _, _ := l.Pending()
	ls, rcv, _, err := LoadPending(l)
	if err != nil {
		t.Fatal(err)
	}
	prior := pend.Generation - 1
	other := pend
	other.Received[0] ^= 0xff
	req := ApplyRequest{ListSet: ls, Received: rcv, ExpectGeneration: &prior, ExpectPending: &other}
	if _, err := Apply(context.Background(), req, deps); !errors.Is(err, ErrPendingChanged) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != before {
		t.Errorf("pushes grew by %d", len(w.cluster.pushes)-before)
	}
	req.ExpectPending = nil
	if st, err := Apply(context.Background(), req, deps); err != nil || st.State != StateApplied {
		t.Fatalf("nil: %+v %v", st, err)
	}
}
