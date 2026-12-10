package policyapply

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestCheckReplaceSize(t *testing.T) {
	big := InForceDetail{JWT: "j2", Received: bytes.Repeat([]byte("x"), 5000)}
	small := InForceDetail{JWT: "j2", Received: []byte("f")}
	t.Run("mem has no limit", func(t *testing.T) {
		l := NewMemLedgerWith(testRecord(1), InForceDetail{JWT: "j"})
		if err := l.CheckReplaceSize(testRecord(1), big); err != nil {
			t.Errorf("MemLedger: %v", err)
		}
	})
	t.Run("kv", func(t *testing.T) {
		ctx := context.Background()
		l := newKVEnv(t).ledger(KVLedgerOptions{MaxValue: 4096})
		unlock, err := l.Lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if err := l.CompareAndCommitDetail(0, testRecord(1), InForceDetail{JWT: "j", Received: []byte("f")}); err != nil {
			t.Fatal(err)
		}
		if err := l.CheckReplaceSize(testRecord(1), big); !errors.Is(err, ErrValueTooLarge) {
			t.Fatalf("over the limit: %v", err)
		}
		if err := l.CheckReplaceSize(testRecord(1), small); err != nil {
			t.Fatalf("under the limit: %v", err)
		}
		if jwt, _ := l.InForceJWT(); jwt != "j" {
			t.Errorf("the check wrote: %q", jwt)
		}
		if err := l.ReplaceInForce(ctx, 1, testRecord(1), small); err != nil {
			t.Errorf("ReplaceInForce refused what the check allowed: %v", err)
		}
		if err := l.ReplaceInForce(ctx, 1, testRecord(1), big); !errors.Is(err, ErrValueTooLarge) {
			t.Errorf("ReplaceInForce allowed what the check refused: %v", err)
		}
	})
}
