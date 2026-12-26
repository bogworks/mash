package endpoint

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/spool"
)

// Run takes the session record away before it returns, when it is stopped and when the lease is lost. The lease is
// still there when it returns: the record is cleared before Close releases the name.
func TestRunRemovesTheSessionRecordBeforeItReturns(t *testing.T) {
	for _, lose := range []bool{false, true} {
		name := "stopped"
		if lose {
			name = "lease lost"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "a")
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			ep, err := Open(ctx, f.cfg("a"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(ep.Close)
			sp := spool.Spool{Dir: t.TempDir() + "/spool"}
			if err := ep.SetSpool(sp, ""); err != nil {
				t.Fatal(err)
			}
			ev := &events{}
			ran := make(chan error, 1)
			go func() { ran <- ep.Run(ctx, ev.deliver) }()
			until(t, "the session record", func() bool { _, found := sp.HookState(); return found })
			if lose {
				ep.loseOwn(&LeaseLostError{Key: ep.key})
			} else {
				cancel()
			}
			select {
			case err := <-ran:
				var lost *LeaseLostError
				if lose != errors.As(err, &lost) || (!lose && err != nil) {
					t.Fatalf("Run: %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("Run did not return")
			}
			if b, found := sp.HookState(); found {
				t.Errorf("the record outlived Run: %s", b)
			}
			if err := leaseEntry(t, f, ep.key); err != nil {
				t.Errorf("the lease when Run returned: %v", err)
			}
		})
	}
}

// A lease lost while the recorder waits for the spool lock: nothing is written once the lock is free.
func TestRecordHookStateLeaseLostWhileWaitingForTheLock(t *testing.T) {
	sp := spool.Spool{Dir: t.TempDir()}
	e := &Endpoint{}
	e.delivery.hl.Bind(sp, time.Now().Add(-time.Minute))
	unlock, err := sp.LockContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { e.RecordHookState(); close(done) }()
	time.Sleep(200 * time.Millisecond) // long enough to reach the wait for the lock
	e.leaseGone.Store(true)
	unlock()
	<-done
	if b, found := sp.HookState(); found {
		t.Errorf("written after the lease was lost: %s", b)
	}
}

// Shutdown's clear does not wait without limit for a held spool lock: it gives up and leaves the record.
func TestClearHookStateGivesUpOnAHeldLock(t *testing.T) {
	old := cleanupLockWait
	cleanupLockWait = 100 * time.Millisecond
	t.Cleanup(func() { cleanupLockWait = old })
	sp := spool.Spool{Dir: t.TempDir()}
	e := &Endpoint{}
	e.delivery.hl.Bind(sp, time.Now().Add(-time.Minute))
	e.RecordHookState()
	unlock, err := sp.LockContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan struct{})
	go func() { e.clearHookState(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the clear still waits for the lock")
	}
	if _, found := sp.HookState(); !found {
		t.Error("the record was removed without the lock")
	}
}
