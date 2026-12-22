package policyapply

import (
	"context"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// The advice for a ledger without the policy file is to apply it again: that apply changes nothing on the servers and
// must leave the file in the ledger.
func TestApplyUnchangedStoresTheMissingFile(t *testing.T) {
	w, l, deps := applyWorld(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) {
		return w.k.build(t, c), nil
	})
	if st, err := Apply(context.Background(), applyReq(), deps); err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	rec, _ := l.InForce()
	tok, _ := l.InForceJWT()
	ls, _, _ := l.InForceListSet()
	old := NewMemLedgerWith(rec, InForceDetail{JWT: tok, ListSet: &ls})
	deps.Ledger = old
	pushes := len(w.cluster.pushes)
	st, err := Apply(context.Background(), applyReq(), deps)
	if err != nil || st.State != StateUnchanged || len(w.cluster.pushes) != pushes {
		t.Fatalf("%+v %v", st, err)
	}
	if got, err := old.InForceReceived(); err != nil || string(got) != "bytes-2" {
		t.Errorf("file in force %q, %v", got, err)
	}
	now, _ := old.InForce()
	if jwt, _ := old.InForceJWT(); now != rec || jwt != tok {
		t.Errorf("record %+v, was %+v", now, rec)
	}
}
