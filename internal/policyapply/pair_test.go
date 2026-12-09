package policyapply

import (
	"errors"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// skewLedger returns, for its first skew reads, a list set that is not the one the record in force describes, as if
// a commit landed between Apply's two reads (#2296).
type skewLedger struct {
	*MemLedger
	stale listset.ListSet
	skew  int
}

func (l *skewLedger) InForceListSet() (listset.ListSet, bool, error) {
	if l.skew > 0 {
		l.skew--
		return l.stale, true, nil
	}
	return l.MemLedger.InForceListSet()
}

// skewDeps is reproofWorld (generation 1 holds set1, the request is set1) whose list set read returns stale first.
func skewDeps(t *testing.T, stale listset.ListSet, skew int) (*skewLedger, ApplyDeps) {
	t.Helper()
	_, _, _, deps := reproofWorld(t)
	sl := &skewLedger{MemLedger: deps.Ledger.(*MemLedger), stale: stale, skew: skew}
	deps.Ledger = sl
	return sl, deps
}

// A list set that is not the record's is read again: the pair that matches is what the unchanged path proves.
func TestApplyRereadsMismatchedPair(t *testing.T) {
	_, deps := skewDeps(t, set2(), 2)
	st, err := reproof(deps)
	if err != nil || st.State != StateUnchanged {
		t.Fatalf("%+v %v", st, err)
	}
}

// gen2Ledger reports the generation as one further on after the first moveAfter in-force reads.
type gen2Ledger struct {
	*skewLedger
	reads, moveAfter int
}

func (l *gen2Ledger) InForce() (listset.Record, error) {
	r, err := l.skewLedger.InForce()
	l.reads++
	if l.reads > l.moveAfter {
		r.Generation++
	}
	return r, err
}

// mismatchedPair is a ledger whose record is set2's while the list set read is always set1.
func mismatchedPair(t *testing.T) (*skewLedger, ApplyDeps) {
	t.Helper()
	sl, deps := skewDeps(t, set1(), 100)
	tok, _ := sl.InForceJWT()
	c2 := compile(t, set2())
	set := set2()
	sl.MemLedger = NewMemLedgerWith(listset.Record{Generation: 1, Signed: listset.DigestCompiled(c2)}, InForceDetail{JWT: tok, ListSet: &set})
	return sl, deps
}

// A pair that never matches while the generation stays is not a race: it is ErrPreviousMismatch, never unchanged and
// never "applied by someone else".
func TestApplyMismatchedPairNeverMatches(t *testing.T) {
	sl, deps := mismatchedPair(t)
	st, err := reproof(deps)
	if !errors.Is(err, ErrPreviousMismatch) || errors.Is(err, ErrGenerationMoved) || st.State == StateUnchanged {
		t.Fatalf("%+v %v", st, err)
	}
	if sl.skew != 97 {
		t.Errorf("read the list set %d times, want 3", 100-sl.skew)
	}
}

// A pair that never matches while the generation really moves is a GenerationMovedError.
func TestApplyMismatchedPairGenerationMoved(t *testing.T) {
	sl, deps := mismatchedPair(t)
	deps.Ledger = &gen2Ledger{skewLedger: sl, moveAfter: 3}
	st, err := reproof(deps)
	var gm *GenerationMovedError
	if !errors.Is(err, ErrGenerationMoved) || !errors.As(err, &gm) || gm.InForce != 2 || st.State == StateUnchanged {
		t.Fatalf("%+v %v", st, err)
	}
}
