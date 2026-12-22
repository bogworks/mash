package ctlkeys

import (
	"errors"
	"os"
	"testing"
	"time"
)

// A command refused the lock says an apply is running only while an apply holds it.
func TestLockSaysWhetherAnApplyHoldsIt(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	a, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		lock  func(time.Duration) (func(), error)
		apply bool
	}{{"apply", a.LockApply, true}, {"another command after it", a.Lock, false}} {
		unlock, err := c.lock(time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, err = a.Lock(10 * time.Millisecond)
		unlock()
		if !errors.Is(err, ErrLocked) || errors.Is(err, ErrApplyRunning) != c.apply {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// A hold taken twice is one hold, and Release frees it for the next writer; WriteAccount holds it while it writes.
func TestAccountHoldAndWriteAccount(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	a, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	h := a.ApplyHold()
	for range 2 {
		if err := h.Take(time.Second); err != nil {
			t.Fatal(err)
		}
	}
	ran := false
	err = a.WriteAccount(10*time.Millisecond, func() error { ran = true; return nil })
	if !errors.Is(err, ErrApplyRunning) || ran {
		t.Errorf("under an apply: ran %v, %v", ran, err)
	}
	h.Release()
	h.Release()
	boom := errors.New("boom")
	err = a.WriteAccount(time.Second, func() error {
		if _, err := a.Lock(10 * time.Millisecond); !errors.Is(err, ErrLocked) {
			t.Errorf("free while writing: %v", err)
		}
		return boom
	})
	if err != boom {
		t.Errorf("err = %v", err)
	}
	unlock, err := a.Lock(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
