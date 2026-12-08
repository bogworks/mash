package policyapply

import (
	"context"
	"errors"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// applyWorld is newWorld with generation 1 in force in a MemLedger that holds its JWT and list set.
func applyWorld(t *testing.T) (*world, *MemLedger, ApplyDeps) {
	t.Helper()
	w := newWorld(t)
	set := set1()
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1, ListSet: &set})
	in := w.run(l, set2(), "bytes-2")
	return w, l, ApplyDeps{
		Ledger: l, Cluster: w.cluster, Prober: w.prober, Witnesses: w.wit, Signer: in.Signer,
		Account: w.k.acctPub, Trust: w.k.trust(t), Signers: w.k.signers, Now: fixedNow,
	}
}

func applyReq() ApplyRequest {
	return ApplyRequest{ListSet: set2(), Received: []byte("bytes-2"), Generation: 2, BaseGeneration: 1}
}

func TestApplyApplied(t *testing.T) {
	w, l, deps := applyWorld(t)
	var signed string
	deps.Signer = withSign(deps.Signer, func(rec listset.Record, c *listset.Compiled) (string, error) {
		signed = w.k.build(t, c)
		return signed, nil
	})
	st, err := Apply(context.Background(), applyReq(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateApplied || !st.InForce || st.Generation != 2 {
		t.Fatalf("%+v", st)
	}
	if rec, _ := l.InForce(); rec.Generation != 2 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if got, _ := l.InForceJWT(); got == "" || got != signed {
		t.Errorf("in-force JWT = %q, want the pushed %q", got, signed)
	}
	if ls, ok, _ := l.InForceListSet(); !ok || ls.Base != 1 {
		t.Errorf("in-force list set = %+v %v", ls, ok)
	}
}

func TestApplyStaleBaseRefusedBeforePush(t *testing.T) {
	w, _, deps := applyWorld(t)
	signed := false
	deps.Signer = withSign(deps.Signer, func(listset.Record, *listset.Compiled) (string, error) {
		signed = true
		return "", errors.New("signed")
	})
	req := applyReq()
	req.BaseGeneration, req.Generation, req.ListSet.Base = 0, 1, 0
	if _, err := Apply(context.Background(), req, deps); !errors.Is(err, listset.ErrStaleBase) {
		t.Fatalf("err = %v", err)
	}
	// A stale base is refused first, even with bad generation arithmetic.
	req = applyReq()
	req.BaseGeneration, req.Generation, req.ListSet.Base = 0, 5, 7
	if _, err := Apply(context.Background(), req, deps); !errors.Is(err, listset.ErrStaleBase) || errors.Is(err, ErrBadGeneration) {
		t.Fatalf("err = %v", err)
	}
	req = applyReq()
	req.Generation = 3
	if _, err := Apply(context.Background(), req, deps); !errors.Is(err, ErrBadGeneration) {
		t.Fatalf("err = %v", err)
	}
	req = applyReq()
	req.ListSet.Base = 0
	if _, err := Apply(context.Background(), req, deps); !errors.Is(err, ErrBadGeneration) {
		t.Fatalf("err = %v", err)
	}
	if signed || len(w.cluster.pushes) != 0 {
		t.Errorf("signed %v, pushes %d", signed, len(w.cluster.pushes))
	}
}

func TestApplyNoListSetInForce(t *testing.T) {
	w, _, deps := applyWorld(t)
	deps.Ledger = NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	if _, err := Apply(context.Background(), applyReq(), deps); !errors.Is(err, ErrNoInForceListSet) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Error("pushed")
	}
}

func TestApplyFirstGeneration(t *testing.T) {
	w, _, deps := applyWorld(t)
	l := NewMemLedger(listset.Record{})
	deps.Ledger = l
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) { return w.k.build(t, c), nil })
	req := ApplyRequest{ListSet: set1(), Received: []byte("bytes-1"), Generation: 1}
	st, err := Apply(context.Background(), req, deps)
	if err != nil || st.Generation != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if got, _ := l.InForceJWT(); got == "" {
		t.Error("no in-force JWT stored")
	}
}

// A failed apply leaves the generation pending with the target and pushes nothing older.
func TestApplyFailedPushStaysPendingForward(t *testing.T) {
	w, l, deps := applyWorld(t)
	w.cluster.failPush["s2"] = true
	st, err := Apply(context.Background(), applyReq(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StatePartial || st.InForce {
		t.Fatalf("%+v", st)
	}
	if _, ok, _ := l.Pending(); !ok {
		t.Error("the generation is not pending")
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("in force = %d", rec.Generation)
	}
	noOlderPush(t, w)
}

func TestRunWithoutStoredJWTFailsClosed(t *testing.T) {
	w := newWorld(t)
	w.cluster.failPush["s2"] = true
	in := w.run(NewMemLedger(w.rec1()), set2(), "bytes-2")
	pushes := len(w.cluster.pushes)
	// A generation in force with no stored JWT: its revocations cannot be kept, so the run is refused before any push.
	if _, err := Run(context.Background(), in); !errors.Is(err, ErrSignedMismatch) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != pushes {
		t.Errorf("pushes %d -> %d", pushes, len(w.cluster.pushes))
	}
}

func TestRunWithoutSigner(t *testing.T) {
	w := newWorld(t)
	in := w.run(NewMemLedger(w.rec1()), set2(), "bytes-2")
	in.Signer = nil
	if _, err := Run(context.Background(), in); !errors.Is(err, ErrNoSigner) {
		t.Fatalf("err = %v", err)
	}
}

func TestSignerFuncs(t *testing.T) {
	var s Signer = SignerFuncs{
		SignFn: func(rec listset.Record, _ *listset.Compiled) (string, error) { return "t", nil },
	}
	if tok, err := s.Sign(listset.Record{}, nil); err != nil || tok != "t" {
		t.Errorf("Sign = %q %v", tok, err)
	}
	empty := SignerFuncs{}
	if _, err := empty.Sign(listset.Record{}, nil); err == nil {
		t.Error("nil SignFn did not fail")
	}
}

// statusLedger is a MemLedger that also holds a latest status.
type statusLedger struct {
	*MemLedger
	st *Status
}

func (l statusLedger) LatestStatus(context.Context) (Status, bool, error) {
	if l.st == nil {
		return Status{}, false, nil
	}
	return *l.st, true, nil
}

// A replay of the document in force is refused like any stale base and writes nothing.
func TestApplyReplayIsStaleBase(t *testing.T) {
	w, l, deps := applyWorld(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) {
		return w.k.build(t, c), nil
	})
	if st, err := Apply(context.Background(), applyReq(), deps); err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	pushes := len(w.cluster.pushes)
	signed := false
	deps.Signer = withSign(deps.Signer, func(listset.Record, *listset.Compiled) (string, error) {
		signed = true
		return "", errors.New("signed")
	})
	stored := Status{Generation: 3, State: StateRefused, UpdatedAt: "stored"}
	sl := statusLedger{MemLedger: l, st: &stored}
	deps.Ledger = sl
	// The same bytes again: the base is now stale.
	st, err := Apply(context.Background(), applyReq(), deps)
	var sb *listset.StaleBaseError
	if !errors.Is(err, listset.ErrStaleBase) || !errors.As(err, &sb) {
		t.Fatalf("err = %v", err)
	}
	if st.State != "" || signed || len(w.cluster.pushes) != pushes {
		t.Errorf("status %+v, signed %v, pushes %d -> %d", st, signed, pushes, len(w.cluster.pushes))
	}
	if stored.UpdatedAt != "stored" || stored.Generation != 3 {
		t.Errorf("status written: %+v", stored)
	}
}

// dropTargetPushes is how many pushes a server loses: the target and its forward re-push.
const dropTargetPushes = 2

// A failed gate with no Provisioner leaves the generation pending: nothing is rolled back.
func TestApplyWithoutProvisionerStaysPending(t *testing.T) {
	w, l, deps := applyWorld(t)
	w.cluster.dropN["s2"] = dropTargetPushes
	if _, err := Apply(context.Background(), applyReq(), deps); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := l.Pending(); !ok {
		t.Error("pending was cleared")
	}
	noOlderPush(t, w)
}

// A list set with the content in force is refused as unchanged before anything is signed or pushed; the record in
// force keeps its generation and nothing becomes pending (ADR 0119).
func TestRunSameContentRefusedAsUnchanged(t *testing.T) {
	w := newWorld(t)
	set := set1()
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1, ListSet: &set})
	same := set1()
	same.Base = 1
	in := w.run(l, same, "bytes-same")
	signed := false
	in.Signer = withSign(in.Signer, func(listset.Record, *listset.Compiled) (string, error) {
		signed = true
		return "", errors.New("signed")
	})
	st, err := Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateRefused || st.InForce || len(st.Refusals) != 1 {
		t.Fatalf("%+v", st)
	}
	want := listset.Refusal{Stage: StageUnchanged, Reason: "same content as generation 1 in force; nothing to apply"}
	if st.Refusals[0] != want {
		t.Errorf("refusal = %+v, want %+v", st.Refusals[0], want)
	}
	if signed || len(w.cluster.pushes) != 0 {
		t.Errorf("signed %v, pushes %d", signed, len(w.cluster.pushes))
	}
	if rec, _ := l.InForce(); rec != w.rec1() {
		t.Errorf("in force = %+v", rec)
	}
	if _, has, _ := l.Pending(); has {
		t.Error("a generation is pending")
	}
	if got, _ := l.InForceJWT(); got != w.j1 {
		t.Error("the stored JWT changed")
	}
}
