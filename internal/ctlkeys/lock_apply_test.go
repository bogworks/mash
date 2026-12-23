package ctlkeys

import (
	"errors"
	"os"
	"path/filepath"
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

// The lock file may be a symlink: neither Lock nor LockApply changes what it points to, unless that is exactly the
// name a policy apply left behind.
func TestLockKeepsWhatItDidNotWrite(t *testing.T) {
	const other = "not mashctl's\n"
	for _, c := range []struct {
		name          string
		apply         bool
		content, want string
	}{
		{"lock", false, other, other},
		{"apply lock", true, other, other},
		{"lock, the name and more", false, applyHolder + other, applyHolder + other},
		{"lock, a left name", false, applyHolder, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			a, err := Open(dir, "")
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, []byte(c.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, lockName)); err != nil {
				t.Fatal(err)
			}
			lock := a.Lock
			if c.apply {
				lock = a.LockApply
			}
			unlock, err := lock(time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			// Without a name in the file, a second writer is told only that the lock is held.
			if _, err := a.Lock(10 * time.Millisecond); !errors.Is(err, ErrLocked) || errors.Is(err, ErrApplyRunning) {
				t.Errorf("second Lock: %v", err)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Errorf("target = %q, want %q", got, c.want)
			}
		})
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
