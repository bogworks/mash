package policyapply

import (
	"errors"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// midReadCommitLedger commits generation 2 (set2) to the underlying ledger the first time the list set is read, as if
// another writer landed between Apply's record read and list set read (#2296, ADR 0232).
type midReadCommitLedger struct {
	*MemLedger
	t     *testing.T
	moved bool
}

func (l *midReadCommitLedger) InForceListSet() (listset.ListSet, bool, error) {
	if !l.moved {
		l.moved = true
		tok, _ := l.MemLedger.InForceJWT()
		set := set2()
		rec := listset.Record{Generation: 2, Signed: listset.DigestCompiled(compile(l.t, set2()))}
		if err := l.MemLedger.CompareAndCommitDetail(1, rec, InForceDetail{JWT: tok, ListSet: &set}); err != nil {
			l.t.Fatal(err)
		}
	}
	return l.MemLedger.InForceListSet()
}

// A generation that moves between the record read and the list set read is refused, never rebased onto: nothing is
// committed as generation 3.
func TestApplyGenerationMovesBetweenPairReads(t *testing.T) {
	_, _, _, deps := reproofWorld(t)
	ml := &midReadCommitLedger{MemLedger: deps.Ledger.(*MemLedger), t: t}
	deps.Ledger = ml
	st, err := reproof(deps)
	var gm *GenerationMovedError
	if !errors.Is(err, ErrGenerationMoved) || !errors.As(err, &gm) || gm.InForce != 2 || st.State == StateUnchanged {
		t.Fatalf("%+v %v", st, err)
	}
	if rec, _ := ml.MemLedger.InForce(); rec.Generation != 2 {
		t.Errorf("generation in force %d, want 2", rec.Generation)
	}
}

// A list set that does not match the record while the generation stays is not a race: it is ErrPreviousMismatch,
// never unchanged and never "applied by someone else".
func TestApplyMismatchedPairNoMove(t *testing.T) {
	_, _, _, deps := reproofWorld(t)
	tok, _ := deps.Ledger.(*MemLedger).InForceJWT()
	set := set2()
	deps.Ledger = NewMemLedgerWith(listset.Record{Generation: 1, Signed: listset.DigestCompiled(compile(t, set1()))}, InForceDetail{JWT: tok, ListSet: &set})
	st, err := reproof(deps)
	if !errors.Is(err, ErrPreviousMismatch) || errors.Is(err, ErrGenerationMoved) || st.State == StateUnchanged {
		t.Fatalf("%+v %v", st, err)
	}
}

// A matching pair is what the unchanged path proves.
func TestApplyMatchedPair(t *testing.T) {
	_, _, _, deps := reproofWorld(t)
	st, err := reproof(deps)
	if err != nil || st.State != StateUnchanged {
		t.Fatalf("%+v %v", st, err)
	}
}
