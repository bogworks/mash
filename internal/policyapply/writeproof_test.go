package policyapply

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
)

// A run with no trust is refused before anything is pushed.
func TestRunRefusesZeroTrust(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.Trust = apply.Trust{}
	_, err := Run(context.Background(), in)
	if !errors.Is(err, ErrNoTrust) || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v, pushes = %d", err, len(w.cluster.pushes))
	}
}

// A record signed by a key the trust does not list is never pushed and no generation is pending.
func TestRunChecksTheRecordBeforePush(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	other, _ := nkeys.CreateAccount()
	otherPub, _ := other.PublicKey()
	tr, err := apply.NewTrust(otherPub, "")
	if err != nil {
		t.Fatal(err)
	}
	in.Trust = tr
	_, err = Run(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "local check") {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Fatalf("pushes = %d", len(w.cluster.pushes))
	}
	if _, has, _ := l.Pending(); has {
		t.Fatal("a pending record was set")
	}
}

type baseSigner struct {
	SignerFuncs
	from, now string
	nowErr    error
}

func (b baseSigner) SignedFrom() string                         { return b.from }
func (b baseSigner) AppliedNow(context.Context) (string, error) { return b.now, b.nowErr }

func TestRunComparesTheBaseBeforePush(t *testing.T) {
	const a, b = "AAAAAAAA1111", "BBBBBBBB2222"
	run := func(from, now string, nowErr error) (*world, *MemLedger, error) {
		w := newWorld(t)
		l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
		in := w.run(l, set2(), "bytes-2")
		in.Signer = baseSigner{SignerFuncs: in.Signer.(SignerFuncs), from: from, now: now, nowErr: nowErr}
		_, err := Run(context.Background(), in)
		return w, l, err
	}
	w, l, err := run(a, b, nil)
	if err == nil || !strings.Contains(err.Error(), "AAAAAAAA") || !strings.Contains(err.Error(), "BBBBBBBB") ||
		strings.Contains(err.Error(), "1111") || strings.Contains(err.Error(), "2222") || strings.Contains(err.Error(), "eyJ") {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Fatal("pushed")
	}
	if _, has, _ := l.Pending(); has {
		t.Fatal("pending set")
	}
	w, _, err = run(a, "", errors.New("servers disagree"))
	if err == nil || !strings.Contains(err.Error(), "disagree") || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v pushes = %d", err, len(w.cluster.pushes))
	}
	if _, _, err = run(a, a, nil); err != nil {
		t.Fatal(err)
	}
}

// A server that reports another record after the push makes the run partial with a proof failure that names it.
func TestRunProvesTheWrite(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	// s2 applies another record (the test records of one account share a jti unless their names differ)
	ac, err := jwt.DecodeAccountClaims(w.j1)
	if err != nil {
		t.Fatal(err)
	}
	ac.Name = "another"
	other, err := ac.Encode(w.k.acct)
	if err != nil {
		t.Fatal(err)
	}
	w.cluster.appliedAs = map[string]string{w.servers[1]: other}
	st, err := Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StatePartial || st.InForce {
		t.Fatalf("%+v", st)
	}
	var named, lines bool
	for _, f := range st.Failing {
		if f.Check == CheckProof && f.Server == w.servers[1] {
			named = true
		}
		if f.Check == CheckProof && f.Server == "" && strings.Contains(f.Detail, "proved by applied record") {
			lines = true
		}
		if strings.Contains(f.Detail, "eyJ") {
			t.Fatalf("a token in %q", f.Detail)
		}
	}
	if !named || !lines {
		t.Fatalf("failing = %+v", st.Failing)
	}
	if _, has, _ := l.Pending(); !has {
		t.Fatal("the generation is not pending")
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Fatalf("generation in force = %d", rec.Generation)
	}
}

func TestRunAppliedWhenEveryServerMatches(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StateApplied || !st.InForce {
		t.Fatalf("%+v %v", st, err)
	}
	if _, has, _ := l.Pending(); has {
		t.Fatal("still pending")
	}
}

type mixedSigner struct {
	SignerFuncs
	mixed bool
}

func (m mixedSigner) Mixed() bool { return m.mixed }

// While the servers hold the in-force and the pending generation's records, only finishing the pending generation
// writes: a new generation is refused before any push, the pending one proceeds.
func TestRunMixedBaseOnlyFinishesPending(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.Signer = mixedSigner{SignerFuncs: in.Signer.(SignerFuncs), mixed: true}
	_, err := Run(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "different generations") || !strings.Contains(err.Error(), "pending") || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v pushes = %d", err, len(w.cluster.pushes))
	}
	if _, has, _ := l.Pending(); has {
		t.Fatal("pending set")
	}

	// Leave generation 2 pending by an interrupted run, then finish it under a mixed base.
	w = newWorld(t)
	l = NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	first := w.run(l, set2(), "bytes-2")
	first.AfterPush = func(context.Context) (map[string][]string, []string, string, error) {
		return nil, nil, "", errors.New("interrupted")
	}
	if _, err := Run(context.Background(), first); err == nil {
		t.Fatal("first attempt succeeded")
	}
	if _, has, _ := l.Pending(); !has {
		t.Fatal("not pending")
	}
	pushes := len(w.cluster.pushes)
	second := w.run(l, set2(), "bytes-2")
	second.Signer = mixedSigner{SignerFuncs: second.Signer.(SignerFuncs), mixed: true}
	_, err = Run(context.Background(), second)
	if err != nil && strings.Contains(err.Error(), "different generations") {
		t.Fatalf("the pending generation was refused: %v", err)
	}
	if len(w.cluster.pushes) <= pushes {
		t.Fatal("the pending generation was not pushed")
	}
}
