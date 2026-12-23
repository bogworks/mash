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

// The path may be swapped for a symlink once the lock is taken: what Lock and LockApply erase and write is in the file
// they locked, not in the one the path names by then.
func TestLockWritesTheFileItLocked(t *testing.T) {
	const other = "not mashctl's\n"
	for _, c := range []struct {
		name          string
		apply         bool
		content, want string // of the locked file
		target        string // what the symlink's target holds, before and after
	}{
		{"lock", false, applyHolder, "", applyHolder},
		{"apply lock", true, applyHolder, applyHolder, applyHolder},
		// The symlink's target holds the name: it says nothing about the file that is locked.
		{"lock, other bytes", false, other, other, applyHolder},
		{"apply lock, other bytes", true, other, other, applyHolder},
		// Only the locked file gets the name: a write through the path shows in one file or the other.
		{"apply lock, empty", true, "", applyHolder, other},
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
			path := filepath.Join(dir, lockName)
			locked := filepath.Join(dir, "locked")
			target := filepath.Join(t.TempDir(), "target")
			for p, content := range map[string]string{path: c.content, target: c.target} {
				if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			afterLock = func() {
				if err := os.Rename(path, locked); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { afterLock = func() {} })
			lock := a.Lock
			if c.apply {
				lock = a.LockApply
			}
			unlock, err := lock(time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			for p, want := range map[string]string{target: c.target, locked: c.want} {
				got, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != want {
					t.Errorf("%s = %q, want %q", filepath.Base(p), got, want)
				}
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
