package policyapply

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// replaceLedgers runs f on a KVLedger (holding the lease) and on a MemLedger, both with generation 1 in force.
func replaceLedgers(t *testing.T, maxValue int, f func(t *testing.T, l ReceivedLedger)) {
	t.Helper()
	ctx := context.Background()
	ls := set2()
	d := InForceDetail{JWT: "jwt-1", ListSet: &ls, Received: []byte("file-1")}
	t.Run("kv", func(t *testing.T) {
		e := newKVEnv(t)
		l := e.ledger(KVLedgerOptions{MaxValue: maxValue})
		unlock, err := l.Lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if err := l.CompareAndCommitDetail(0, testRecord(1), d); err != nil {
			t.Fatal(err)
		}
		f(t, l)
	})
	t.Run("mem", func(t *testing.T) {
		f(t, NewMemLedgerWith(testRecord(1), d))
	})
}

func TestInForceReceivedKept(t *testing.T) {
	replaceLedgers(t, 0, func(t *testing.T, l ReceivedLedger) {
		got, err := l.InForceReceived()
		if err != nil || !bytes.Equal(got, []byte("file-1")) {
			t.Fatalf("received = %q, %v", got, err)
		}
		// A plain commit keeps no file: the read says to apply again.
		if err := l.CompareAndCommit(1, testRecord(2)); err != nil {
			t.Fatal(err)
		}
		if _, err := l.InForceReceived(); !errors.Is(err, ErrNoReceivedInForce) || !strings.Contains(err.Error(), "apply the policy file again") {
			t.Fatalf("after a plain commit: %v", err)
		}
	})
}

func TestInForceReceivedAbsentOnOldValue(t *testing.T) {
	e := newKVEnv(t)
	l := e.ledger(KVLedgerOptions{})
	if _, err := l.InForceReceived(); !errors.Is(err, ErrNoReceivedInForce) {
		t.Fatalf("empty ledger: %v", err)
	}
	ls := set2()
	// An old value: in force with a JWT and list set, written without the field.
	if err := l.CompareAndCommitDetail(0, testRecord(1), InForceDetail{JWT: "j", ListSet: &ls}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.InForceReceived(); !errors.Is(err, ErrNoReceivedInForce) {
		t.Fatalf("old value: %v", err)
	}
	if (InForceDetail{}).HasReceived() || !(InForceDetail{Received: []byte("x")}).HasReceived() {
		t.Error("HasReceived")
	}
	if _, err := NewMemLedger(testRecord(1)).InForceReceived(); !errors.Is(err, ErrNoReceivedInForce) {
		t.Fatalf("mem: %v", err)
	}
}

func TestReplaceInForceSameGeneration(t *testing.T) {
	replaceLedgers(t, 0, func(t *testing.T, l ReceivedLedger) {
		ctx := context.Background()
		ls2 := set2()
		rec := listset.Record{Generation: 1, Received: listset.Digest{1}, Content: listset.Digest{7}, Signed: listset.Digest{8}}
		if err := l.ReplaceInForce(ctx, 1, rec, InForceDetail{JWT: "jwt-2", ListSet: &ls2, Received: []byte("file-2")}); err != nil {
			t.Fatal(err)
		}
		if got, _ := l.InForce(); got != rec {
			t.Errorf("record = %+v, want %+v", got, rec)
		}
		if jwt, _ := l.InForceJWT(); jwt != "jwt-2" {
			t.Errorf("jwt = %q", jwt)
		}
		if got, ok, _ := l.InForceListSet(); !ok || listset.DigestListSet(got) != listset.DigestListSet(ls2) {
			t.Errorf("list set = %v", ok)
		}
		if got, err := l.InForceReceived(); err != nil || string(got) != "file-2" {
			t.Errorf("received = %q %v", got, err)
		}
		// The generation did not move: the next apply still bases on 1.
		if err := l.CompareAndCommit(1, testRecord(2)); err != nil {
			t.Errorf("commit on base 1: %v", err)
		}
	})
}

func TestReplaceInForceRefusals(t *testing.T) {
	replaceLedgers(t, 0, func(t *testing.T, l ReceivedLedger) {
		ctx := context.Background()
		d := InForceDetail{JWT: "jwt-x", Received: []byte("file-x")}
		if err := l.ReplaceInForce(ctx, 2, testRecord(2), d); !errors.Is(err, ErrReplaceGeneration) {
			t.Errorf("wrong generation: %v", err)
		}
		if err := l.ReplaceInForce(ctx, 1, testRecord(2), d); !errors.Is(err, ErrReplaceGeneration) {
			t.Errorf("record of another generation: %v", err)
		}
		if err := l.SetPending(testRecord(2)); err != nil {
			t.Fatal(err)
		}
		if err := l.ReplaceInForce(ctx, 1, testRecord(1), d); !errors.Is(err, ErrReplacePending) {
			t.Errorf("pending: %v", err)
		}
		if got, _ := l.InForceReceived(); string(got) != "file-1" {
			t.Errorf("a refusal wrote: %q", got)
		}
		if jwt, _ := l.InForceJWT(); jwt != "jwt-1" {
			t.Errorf("a refusal wrote the jwt: %q", jwt)
		}
	})
}

func TestReplaceInForceOverLimitRefused(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	l := e.ledger(KVLedgerOptions{MaxValue: 4096})
	unlock, err := l.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := l.CompareAndCommitDetail(0, testRecord(1), InForceDetail{JWT: "j", Received: []byte("f")}); err != nil {
		t.Fatal(err)
	}
	err = l.ReplaceInForce(ctx, 1, testRecord(1), InForceDetail{JWT: "j2", Received: bytes.Repeat([]byte("x"), 5000)})
	if !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("over the limit: %v", err)
	}
	if jwt, _ := l.InForceJWT(); jwt != "j" {
		t.Errorf("the refused value was written: %q", jwt)
	}
}

func TestReplaceInForceNeedsLease(t *testing.T) {
	e := newKVEnv(t)
	l := e.ledger(KVLedgerOptions{})
	if err := l.CompareAndCommitDetail(0, testRecord(1), InForceDetail{JWT: "j", Received: []byte("f")}); err != nil {
		t.Fatal(err)
	}
	err := l.ReplaceInForce(context.Background(), 1, testRecord(1), InForceDetail{JWT: "j2"})
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("without the lock: %v", err)
	}
}
