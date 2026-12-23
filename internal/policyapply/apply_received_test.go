package policyapply

import (
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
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

// limitedLedger refuses a replacement whose policy file is over max, as a KVLedger refuses a value over its limit, and
// counts the replacements.
type limitedLedger struct {
	*MemLedger
	max, replaced int
}

func (l *limitedLedger) CheckReplaceSize(_ listset.Record, d InForceDetail) error {
	if len(d.Received) > l.max {
		return ErrValueTooLarge
	}
	return nil
}

func (l *limitedLedger) ReplaceInForce(ctx context.Context, gen uint64, rec listset.Record, d InForceDetail) error {
	l.replaced++
	return l.MemLedger.ReplaceInForce(ctx, gen, rec, d)
}

// An unchanged apply of another file stores it at the same generation, after the size check; the same file again
// writes nothing.
func TestApplyUnchangedStoresAChangedFileWithinTheLimit(t *testing.T) {
	ctx := context.Background()
	w, mem, deps := applyWorld(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) {
		return w.k.build(t, c), nil
	})
	if st, err := Apply(ctx, applyReq(), deps); err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	l := &limitedLedger{MemLedger: mem, max: 10}
	deps.Ledger = l
	rec, _ := l.InForce()
	req := applyReq()
	req.Received = []byte("a file over the limit")
	if _, err := Apply(ctx, req, deps); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("over the limit: %v", err)
	}
	if now, _ := l.InForce(); l.replaced != 0 || now != rec {
		t.Errorf("replacements %d, record %+v, was %+v", l.replaced, now, rec)
	}
	l.max = 1 << 20
	for range 2 {
		if st, err := Apply(ctx, req, deps); err != nil || st.State != StateUnchanged || st.Generation != rec.Generation {
			t.Fatalf("%+v %v", st, err)
		}
	}
	if got, err := l.InForceReceived(); err != nil || string(got) != string(req.Received) {
		t.Errorf("file in force %q, %v", got, err)
	}
	if now, _ := l.InForce(); l.replaced != 1 || now.Generation != rec.Generation || now.Received != sha256.Sum256(req.Received) || now.Signed != rec.Signed || now.Content != rec.Content {
		t.Errorf("replacements %d, record %+v, was %+v", l.replaced, now, rec)
	}
}

// The file of an unchanged apply is stored with the list set lowered from it, which policy show prints, and with that
// list set's digest: a rule for a group with no endpoint compiles to nothing and is still in force (#2702).
func TestApplyUnchangedStoresTheListSetOfTheFile(t *testing.T) {
	ctx := context.Background()
	w, l, deps := applyWorld(t)
	deps.Signer = withSign(deps.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) {
		return w.k.build(t, c), nil
	})
	if st, err := Apply(ctx, applyReq(), deps); err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	was, _ := l.InForce()
	tok, _ := l.InForceJWT()
	req := applyReq()
	req.ListSet.Rules = []listset.GroupRule{{From: "foo.new", To: "foo.c", Verbs: []listset.Verb{listset.Mail}, Effect: listset.Allow}}
	req.Received = []byte("bytes-2 and a rule for new")
	req.ListSet.Base = 0 // the stored base is kept
	st, err := Apply(ctx, req, deps)
	if err != nil || st.State != StateUnchanged {
		t.Fatalf("%+v %v", st, err)
	}
	ls, ok, err := l.InForceListSet()
	if err != nil || !ok || !reflect.DeepEqual(ls.Rules, req.ListSet.Rules) || ls.Base != 1 {
		t.Errorf("list set in force %+v, %v, %v; want the rules %+v on base 1", ls, ok, err, req.ListSet.Rules)
	}
	want := listset.Record{Generation: was.Generation, Received: sha256.Sum256(req.Received), Content: listset.DigestListSet(ls), Signed: was.Signed}
	if now, _ := l.InForce(); now != want || now.Content == was.Content {
		t.Errorf("record %+v, want %+v (was %+v)", now, want, was)
	}
	if now, _ := l.InForceJWT(); now != tok {
		t.Error("the account JWT in force was replaced")
	}
	if st.Content != want.Content.String() {
		t.Errorf("status content %s, want %s", st.Content, want.Content)
	}

	// A ledger left with the new file beside the old list set (#2702) is put right by applying that file again.
	stale := ls
	stale.Rules = applyReq().ListSet.Rules
	rec := want
	rec.Content = listset.DigestListSet(stale)
	if err := l.ReplaceInForce(ctx, rec.Generation, rec, InForceDetail{JWT: tok, ListSet: &stale, Received: req.Received}); err != nil {
		t.Fatal(err)
	}
	if st, err = Apply(ctx, req, deps); err != nil || st.State != StateUnchanged || st.Content != want.Content.String() {
		t.Fatalf("%+v %v", st, err)
	}
	if got, ok, err := l.InForceListSet(); err != nil || !ok || !reflect.DeepEqual(got.Rules, req.ListSet.Rules) {
		t.Errorf("list set in force %+v, %v, %v; want the rules %+v", got, ok, err, req.ListSet.Rules)
	}
}
