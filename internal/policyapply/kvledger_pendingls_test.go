package policyapply

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The pending list set and the received bytes live in the pending key with the JWT, round-trip, are dropped by
// ClearPending, and a value over the limit is refused (not skipped).
func TestKVLedgerPendingListSet(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	l := e.ledger(KVLedgerOptions{})
	unlock, err := l.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ls := set2()
	if err := l.SetPendingDetail(testRecord(2), "jwt-2", ls, []byte("bytes-2")); err != nil {
		t.Fatal(err)
	}
	got, rcv, ok, err := l.PendingListSet()
	if err != nil || !ok || string(rcv) != "bytes-2" || got.Base != ls.Base {
		t.Fatalf("%+v %q %v %v", got, rcv, ok, err)
	}
	if j, _ := l.PendingJWT(); j != "jwt-2" {
		t.Errorf("pending JWT = %q", j)
	}
	// Another pending record never returns this one's list set.
	if err := l.SetPending(testRecord(3)); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := l.PendingListSet(); ok {
		t.Error("a list set for another record is returned")
	}
	// A pending JWT without a list set (written before they were kept) reports none.
	if err := l.SetPendingJWT(testRecord(3), "old"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := l.PendingListSet(); ok {
		t.Error("a list set is reported for a JWT-only pending value")
	}
	if err := l.SetPendingDetail(testRecord(3), "j3", ls, []byte("b3")); err != nil {
		t.Fatal(err)
	}
	if err := l.ClearPending(); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := l.PendingListSet(); ok {
		t.Error("list set after ClearPending")
	}
	pk, err := e.kv.Get(ctx, PendingJWTKey(kvAccount))
	if err != nil || strings.Contains(string(pk.Value()), "listset") {
		t.Errorf("pending key not cleared: %v", err)
	}
	if err := l.SetPendingDetail(testRecord(4), "j", ls, make([]byte, 2<<20)); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("err = %v, want ErrValueTooLarge", err)
	}
}

// CheckPendingSize refuses what SetPendingDetail would refuse and writes nothing.
func TestKVLedgerCheckPendingSize(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	l := e.ledger(KVLedgerOptions{MaxValue: 4096})
	ls := set2()
	if err := l.CheckPendingSize(testRecord(2), "j", ls, []byte("small")); err != nil {
		t.Fatalf("small: %v", err)
	}
	err := l.CheckPendingSize(testRecord(2), "j", ls, make([]byte, 8000))
	if !errors.Is(err, ErrValueTooLarge) || !strings.Contains(err.Error(), "limit 4096") {
		t.Fatalf("large: %v", err)
	}
	if _, err := e.kv.Get(ctx, PendingJWTKey(kvAccount)); err == nil {
		t.Error("CheckPendingSize wrote the pending key")
	}
}
