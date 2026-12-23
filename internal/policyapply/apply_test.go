package policyapply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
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
	return ApplyRequest{ListSet: set2(), Received: []byte("bytes-2")}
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
	if got, err := l.InForceReceived(); err != nil || !bytes.Equal(got, applyReq().Received) {
		t.Errorf("in-force received = %q, %v; want the file applied", got, err)
	}
}

func u64(n uint64) *uint64 { return &n }

// An expectation that is not the generation in force is refused before the plan, the witnesses, the signer and any push.
func TestApplyExpectGenerationRefusedBeforePush(t *testing.T) {
	w, _, deps := applyWorld(t)
	signed, opened, planned := false, false, false
	deps.Signer = withSign(deps.Signer, func(listset.Record, *listset.Compiled) (string, error) {
		signed = true
		return "", errors.New("signed")
	})
	deps.OpenWitnesses = func(context.Context, *listset.Compiled, *listset.Compiled, Expect) (Witnesses, error) {
		opened = true
		return nil, errors.New("opened")
	}
	for _, exp := range []uint64{0, 2, 7} {
		req := applyReq()
		req.ExpectGeneration = u64(exp)
		req.OnPlan = func(listset.Plan) { planned = true }
		_, err := Apply(context.Background(), req, deps)
		var eg *ExpectGenerationError
		if !errors.Is(err, ErrExpectGeneration) || !errors.As(err, &eg) || eg.Expected != exp || eg.InForce != 1 {
			t.Fatalf("expect %d: err = %v", exp, err)
		}
	}
	if signed || opened || planned || len(w.cluster.pushes) != 0 {
		t.Errorf("signed %v, opened %v, planned %v, pushes %d", signed, opened, planned, len(w.cluster.pushes))
	}
}

// The expectation that matches is applied, and the list set's base is the generation in force, whatever it carried.
func TestApplyExpectGenerationMatches(t *testing.T) {
	w, l, deps := applyWorld(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) { return w.k.build(t, c), nil })
	req := applyReq()
	req.ListSet.Base = 9
	req.ExpectGeneration = u64(1)
	st, err := Apply(context.Background(), req, deps)
	if err != nil || st.State != StateApplied || st.Generation != 2 {
		t.Fatalf("%+v %v", st, err)
	}
	if ls, ok, _ := l.InForceListSet(); !ok || ls.Base != 1 {
		t.Errorf("in-force list set = %+v %v", ls, ok)
	}
}

// movingLedger commits another generation between Apply's read and Run's lock.
type movingLedger struct {
	*MemLedger
	rec  listset.Record
	once bool
}

func (l *movingLedger) Lock(ctx context.Context) (func(), error) {
	if !l.once {
		l.once = true
		if err := l.MemLedger.CompareAndCommit(1, l.rec); err != nil {
			return nil, err
		}
	}
	return l.MemLedger.Lock(ctx)
}

// A generation that is applied by someone else between the read and the lock changes nothing here.
func TestApplyGenerationMovedBeforePush(t *testing.T) {
	w, l, deps := applyWorld(t)
	signed := false
	deps.Signer = withSign(deps.Signer, func(listset.Record, *listset.Compiled) (string, error) {
		signed = true
		return "", errors.New("signed")
	})
	deps.Ledger = &movingLedger{MemLedger: l, rec: listset.Record{Generation: 2, Content: listset.Digest{9}, Signed: listset.Digest{9}}}
	req := applyReq()
	req.ExpectGeneration = u64(1)
	_, err := Apply(context.Background(), req, deps)
	var gm *GenerationMovedError
	if !errors.Is(err, ErrGenerationMoved) || !errors.As(err, &gm) || gm.InForce != 2 {
		t.Fatalf("err = %v", err)
	}
	if want := "generation 2 was applied by another run"; !strings.Contains(err.Error(), want) {
		t.Errorf("err = %q, want it to say %q", err, want)
	}
	if signed || len(w.cluster.pushes) != 0 {
		t.Errorf("signed %v, pushes %d", signed, len(w.cluster.pushes))
	}
}

// A dry run reports the plan and does nothing: no witnesses, no lock, no sign, no push, no write.
func TestApplyDryRunDoesNothing(t *testing.T) {
	w, l, deps := applyWorld(t)
	signed, opened := false, false
	deps.Signer = withSign(deps.Signer, func(listset.Record, *listset.Compiled) (string, error) {
		signed = true
		return "", errors.New("signed")
	})
	deps.OpenWitnesses = func(context.Context, *listset.Compiled, *listset.Compiled, Expect) (Witnesses, error) {
		opened = true
		return nil, errors.New("opened")
	}
	deps.Ledger = lockCounter{MemLedger: l, n: new(atomic.Int32)}
	var plans []listset.Plan
	req := applyReq()
	req.DryRun = true
	req.OnPlan = func(p listset.Plan) { plans = append(plans, p) }
	st, err := Apply(context.Background(), req, deps)
	if err != nil || st.State != StateDryRun || st.InForce || st.Generation != 2 {
		t.Fatalf("%+v %v", st, err)
	}
	if len(plans) != 1 || plans[0].Refused || len(plans[0].Endpoints) == 0 {
		t.Fatalf("plans = %+v", plans)
	}
	if signed || opened || len(w.cluster.pushes) != 0 || deps.Ledger.(lockCounter).locked() != 0 {
		t.Errorf("signed %v, opened %v, pushes %d, locks %d", signed, opened, len(w.cluster.pushes), deps.Ledger.(lockCounter).locked())
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if _, ok, _ := l.Pending(); ok {
		t.Error("pending")
	}
	if b, _ := json.Marshal(st); !strings.Contains(string(b), `"state":"dry-run"`) {
		t.Errorf("json = %s", b)
	}
}

type lockCounter struct {
	*MemLedger
	n *atomic.Int32
}

func (l lockCounter) Lock(ctx context.Context) (func(), error) {
	l.n.Add(1)
	return l.MemLedger.Lock(ctx)
}
func (l lockCounter) locked() int { return int(l.n.Load()) }

// A refused list set comes back as its refused Status and a typed *Refusals, from the plan (nothing signed, no
// witnesses) and, for the same content, from the dry run too.
func TestApplyRefusalsAreTyped(t *testing.T) {
	for _, dry := range []bool{false, true} {
		w, _, deps := applyWorld(t)
		opened := false
		deps.OpenWitnesses = func(context.Context, *listset.Compiled, *listset.Compiled, Expect) (Witnesses, error) {
			opened = true
			return nil, errors.New("opened")
		}
		req := applyReq()
		req.DryRun = dry
		req.ListSet.Senders = append(req.ListSet.Senders, listset.SenderLists{Sender: "bar.c.x"}) // another owner's sender
		st, err := Apply(context.Background(), req, deps)
		var rf *Refusals
		if !errors.As(err, &rf) || len(rf.List) == 0 || st.State != StateRefused || len(st.Refusals) != len(rf.List) {
			t.Fatalf("dry %v: %+v %v", dry, st, err)
		}
		if opened || len(w.cluster.pushes) != 0 {
			t.Errorf("dry %v: opened %v, pushes %d", dry, opened, len(w.cluster.pushes))
		}
	}
	// The content in force again is not a refusal: nothing to apply, and the servers hold it.
	_, _, deps := applyWorld(t)
	req := ApplyRequest{ListSet: set1(), Received: []byte("bytes-1")}
	st, err := Apply(context.Background(), req, deps)
	if err != nil || st.State != StateUnchanged || st.Generation != 1 {
		t.Fatalf("%+v %v", st, err)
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
	req := ApplyRequest{ListSet: set1(), Received: []byte("bytes-1")}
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
	if !errors.Is(err, ErrPending) || errors.Is(err, ErrGenerationMoved) {
		t.Fatalf("err = %v", err)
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

// A replay of the document in force is "unchanged": no generation, no push, no signing, no ledger write; every
// server is proved to hold the in-force JWT again (REQ-011).
func TestApplyReplayIsUnchanged(t *testing.T) {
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
	// The same bytes again: the content is now in force.
	st, err := Apply(context.Background(), applyReq(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateUnchanged || st.Generation != 2 || st.InForce || signed || len(w.cluster.pushes) != pushes {
		t.Errorf("status %+v, signed %v, pushes %d -> %d", st, signed, pushes, len(w.cluster.pushes))
	}
	if st.Proof == nil || len(st.Proof.ByApplied)+len(st.Proof.ByStored) == 0 {
		t.Errorf("no proof: %+v", st.Proof)
	}
	if rec, _ := l.InForce(); rec.Generation != 2 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if _, has, _ := l.Pending(); has {
		t.Error("pending")
	}
	if stored.UpdatedAt != "stored" || stored.Generation != 3 {
		t.Errorf("status written: %+v", stored)
	}
}

// Unchanged content, and a server that does not hold the in-force JWT: an error naming it, partial, no ledger change.
func TestApplyUnchangedServerLacksInForce(t *testing.T) {
	w, l, deps := applyWorld(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) {
		return w.k.build(t, c), nil
	})
	if st, err := Apply(context.Background(), applyReq(), deps); err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	w.cluster.jwts["s2"] = w.j1 // s2 holds generation 1 again
	pushes := len(w.cluster.pushes)
	st, err := Apply(context.Background(), applyReq(), deps)
	if err == nil || !strings.Contains(err.Error(), "s2") || errors.Is(err, ErrPending) {
		t.Fatalf("err = %v", err)
	}
	if st.State != StatePartial || len(st.Failing) == 0 || st.Failing[0].Server != "s2" {
		t.Errorf("status %+v", st)
	}
	if len(w.cluster.pushes) != pushes {
		t.Error("pushed")
	}
	if rec, _ := l.InForce(); rec.Generation != 2 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if _, has, _ := l.Pending(); has {
		t.Error("pending")
	}
	// DryRun contacts no server and says it is a dry run (#2315), with the generation in force.
	req := applyReq()
	req.DryRun = true
	if st, err := Apply(context.Background(), req, deps); err != nil || st.State != StateDryRun || st.Generation != 2 {
		t.Errorf("dry run: %+v %v", st, err)
	}
}

// dropTargetPushes is how many pushes a server loses: the target and its forward re-push.
const dropTargetPushes = 2

// A failed gate with no Provisioner leaves the generation pending: nothing is rolled back.
func TestApplyWithoutProvisionerStaysPending(t *testing.T) {
	w, l, deps := applyWorld(t)
	w.cluster.dropN["s2"] = dropTargetPushes
	if _, err := Apply(context.Background(), applyReq(), deps); !errors.Is(err, ErrPending) {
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

// bumpOnLockLedger commits another generation when the lease is taken, as an apply that wins the race would.
type bumpOnLockLedger struct {
	*MemLedger
	rec  listset.Record
	from uint64
}

func (l *bumpOnLockLedger) Lock(ctx context.Context) (func(), error) {
	if err := l.MemLedger.CompareAndCommit(l.from, l.rec); err != nil {
		return nil, err
	}
	return l.MemLedger.Lock(ctx)
}

// Unchanged is proved under the lease: a generation that moved after the first read is a GenerationMovedError, and
// nothing is proved or pushed.
func TestApplyUnchangedGenerationMovedUnderLease(t *testing.T) {
	w, l, deps := applyWorld(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) { return w.k.build(t, c), nil })
	if st, err := Apply(context.Background(), applyReq(), deps); err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	pushes := len(w.cluster.pushes)
	deps.Ledger = &bumpOnLockLedger{MemLedger: l, from: 2, rec: listset.Record{Generation: 3, Content: listset.Digest{9}, Signed: listset.Digest{9}}}
	st, err := Apply(context.Background(), applyReq(), deps)
	var gm *GenerationMovedError
	if !errors.Is(err, ErrGenerationMoved) || !errors.As(err, &gm) || gm.InForce != 3 {
		t.Fatalf("err = %v, status %+v", err, st)
	}
	if st.State == StateUnchanged || st.Proof != nil || len(w.cluster.pushes) != pushes {
		t.Errorf("status %+v, pushes %d -> %d", st, pushes, len(w.cluster.pushes))
	}
}

// Unchanged takes the lease and releases it; a dry run takes none.
func TestApplyUnchangedLeaseAndDryRun(t *testing.T) {
	w, l, deps := applyWorld(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) { return w.k.build(t, c), nil })
	if _, err := Apply(context.Background(), applyReq(), deps); err != nil {
		t.Fatal(err)
	}
	lc := lockCounter{MemLedger: l, n: new(atomic.Int32)}
	deps.Ledger = lc
	if st, err := Apply(context.Background(), applyReq(), deps); err != nil || st.State != StateUnchanged || lc.locked() != 1 {
		t.Fatalf("%+v %v locks %d", st, err, lc.locked())
	}
	req := applyReq()
	req.DryRun = true
	if st, err := Apply(context.Background(), req, deps); err != nil || st.State != StateDryRun || lc.locked() != 1 {
		t.Fatalf("dry: %+v %v locks %d", st, err, lc.locked())
	}
}

// Apply counts the revocations of the JWT in force against the size, as the run does (#2297): a list set that fits
// with none but not with them is refused at the size stage by a dry run, by Apply's plan, and by Run itself (called
// directly, since Apply's plan refuses first and never reaches the run's own check).
func TestApplyDryRunSizeCountsInForceRevocations(t *testing.T) {
	w := newWorld(t)
	set := set1()
	j1 := w.j1
	for i := 0; i < 200; i++ {
		j1 = revokedAt(t, w.k, j1, freshUserPub(t), 2_000_000_000)
	}
	c2 := compile(t, set2())
	bare, err := listset.MeasureEndpoints(c2, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	full, err := listset.MeasureEndpoints(c2, 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	if full.AccountBytes <= bare.AccountBytes {
		t.Fatalf("revocations do not grow the account: %d vs %d", full.AccountBytes, bare.AccountBytes)
	}
	limits := []listset.ServerLimits{{Server: "tight", MaxAccountJWT: bare.AccountBytes}}
	for _, dry := range []bool{true, false} {
		l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: j1, ListSet: &set})
		in := w.run(l, set2(), "bytes-2")
		deps := ApplyDeps{
			Ledger: l, Cluster: w.cluster, Prober: w.prober, Witnesses: w.wit, Signer: in.Signer,
			Account: w.k.acctPub, Trust: w.k.trust(t), Signers: w.k.signers, Now: fixedNow, ServerLimits: limits,
		}
		req := applyReq()
		req.DryRun = dry
		st, err := Apply(context.Background(), req, deps)
		if st.State != StateRefused || len(st.Refusals) == 0 || st.Refusals[0].Stage != listset.StageSize {
			t.Errorf("dry %v: want a size refusal, got %+v (err %v)", dry, st, err)
		}
	}

	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: j1, ListSet: &set})
	in := w.run(l, set2(), "bytes-2")
	in.ServerLimits = limits
	st, err := Run(context.Background(), in)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if st.State != StateRefused || len(st.Refusals) == 0 || st.Refusals[0].Stage != listset.StageSize {
		t.Errorf("run: want a size refusal, got %+v", st)
	}
	if rec, _ := l.InForce(); rec != w.rec1() {
		t.Errorf("run refused but in force = %+v", rec)
	}
}

// The revocations are counted only when the content changes: the same list set as in force is proved unchanged
// (or reported as a dry run), never refused for size, as the run and mashctl policy plan do (#2297).
func TestApplyUnchangedSizeIgnoresInForceRevocations(t *testing.T) {
	w := newWorld(t)
	set := set1()
	j1 := w.j1
	for i := 0; i < 200; i++ {
		j1 = revokedAt(t, w.k, j1, freshUserPub(t), 2_000_000_000)
	}
	c1 := compile(t, set1())
	bare, err := listset.MeasureEndpoints(c1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	full, err := listset.MeasureEndpoints(c1, 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	if full.AccountBytes <= bare.AccountBytes {
		t.Fatalf("revocations do not grow the account: %d vs %d", full.AccountBytes, bare.AccountBytes)
	}
	limits := []listset.ServerLimits{{Server: "tight", MaxAccountJWT: bare.AccountBytes}}
	for _, dry := range []bool{true, false} {
		// The cluster serves the JWT in force, revocations included, so the same content is proved on every server.
		cluster := newCluster(j1, w.servers...)
		prober := fakeProber{cluster: cluster, byGen: map[uint64]*listset.Compiled{1: w.c1, 2: w.c2}, allow: map[string]bool{}}
		l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: j1, ListSet: &set})
		in := w.run(l, set1(), "bytes-1")
		deps := ApplyDeps{
			Ledger: l, Cluster: cluster, Prober: prober, Witnesses: w.wit, Signer: in.Signer,
			Account: w.k.acctPub, Trust: w.k.trust(t), Signers: w.k.signers, Now: fixedNow, ServerLimits: limits,
		}
		req := ApplyRequest{ListSet: set1(), Received: []byte("bytes-1"), DryRun: dry}
		st, err := Apply(context.Background(), req, deps)
		want := StateUnchanged
		if dry {
			want = StateDryRun
		}
		if err != nil || st.State != want || len(st.Refusals) != 0 || len(st.Failing) != 0 {
			t.Errorf("dry %v: want state %v, no error, no refusal, got %+v (err %v)", dry, want, st, err)
		}
	}
}

// A server limit that has fallen below the estimate refuses a changed list set at the size stage, but never the
// content in force (#2404): that is proved unchanged, and nothing is pushed.
func TestApplyUnchangedIgnoresServerLimits(t *testing.T) {
	w := newWorld(t)
	set := set1()
	limits := []listset.ServerLimits{{Server: "tiny", MaxConnectLine: 300}}
	for _, dry := range []bool{true, false} {
		cluster := newCluster(w.j1, w.servers...)
		prober := fakeProber{cluster: cluster, byGen: map[uint64]*listset.Compiled{1: w.c1, 2: w.c2}, allow: map[string]bool{}}
		l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1, ListSet: &set})
		in := w.run(l, set1(), "bytes-1")
		deps := ApplyDeps{
			Ledger: l, Cluster: cluster, Prober: prober, Witnesses: w.wit, Signer: in.Signer,
			Account: w.k.acctPub, Trust: w.k.trust(t), Signers: w.k.signers, Now: fixedNow, ServerLimits: limits,
		}
		req := ApplyRequest{ListSet: set1(), Received: []byte("bytes-1"), DryRun: dry}
		st, err := Apply(context.Background(), req, deps)
		want := StateUnchanged
		if dry {
			want = StateDryRun
		}
		if err != nil || st.State != want || len(st.Refusals) != 0 || len(cluster.pushes) != 0 {
			t.Errorf("dry %v: want state %v, no error, no pushes, got %+v (err %v, pushes %d)", dry, want, st, err, len(cluster.pushes))
		}
	}
}

func TestApplyChangedStillRefusedByServerLimits(t *testing.T) {
	w := newWorld(t)
	set := set1()
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1, ListSet: &set})
	in := w.run(l, set2(), "bytes-2")
	deps := ApplyDeps{
		Ledger: l, Cluster: w.cluster, Prober: w.prober, Witnesses: w.wit, Signer: in.Signer,
		Account: w.k.acctPub, Trust: w.k.trust(t), Signers: w.k.signers, Now: fixedNow,
		ServerLimits: []listset.ServerLimits{{Server: "tiny", MaxConnectLine: 300}},
	}
	st, err := Apply(context.Background(), applyReq(), deps)
	var r *Refusals
	if !errors.As(err, &r) || st.State != StateRefused || len(st.Refusals) == 0 || st.Refusals[0].Stage != listset.StageSize || len(w.cluster.pushes) != 0 {
		t.Fatalf("want a size refusal, got %+v (err %v)", st, err)
	}
}

// rewriteOnLockLedger replaces the record in force at the same generation when the lease is taken, as an endpoint
// create that wins the race would.
type rewriteOnLockLedger struct {
	*MemLedger
	rec listset.Record
	d   InForceDetail
}

func (l *rewriteOnLockLedger) Lock(ctx context.Context) (func(), error) {
	if err := l.MemLedger.ReplaceInForce(ctx, l.rec.Generation, l.rec, l.d); err != nil {
		return nil, err
	}
	return l.MemLedger.Lock(ctx)
}

// A create changes the compiled list set in force and keeps the generation: an apply planned before it is a conflict,
// never unchanged.
func TestApplyUnchangedListSetRewrittenUnderLease(t *testing.T) {
	w, l, deps := applyWorld(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) { return w.k.build(t, c), nil })
	if st, err := Apply(context.Background(), applyReq(), deps); err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	pushes := len(w.cluster.pushes)
	rec, _ := l.InForce()
	rec.Content, rec.Signed = listset.Digest{9}, listset.Digest{9}
	tok, _ := l.InForceJWT()
	set := set1()
	deps.Ledger = &rewriteOnLockLedger{MemLedger: l, rec: rec, d: InForceDetail{JWT: tok, ListSet: &set, Received: []byte("bytes-2")}}
	st, err := Apply(context.Background(), applyReq(), deps)
	var gm *GenerationMovedError
	if !errors.Is(err, ErrGenerationMoved) || !errors.As(err, &gm) || gm.InForce != 2 || !gm.Rewritten {
		t.Fatalf("err = %v, status %+v", err, st)
	}
	if st.State == StateUnchanged || st.Proof != nil || len(w.cluster.pushes) != pushes {
		t.Errorf("status %+v, pushes %d -> %d", st, pushes, len(w.cluster.pushes))
	}
}
