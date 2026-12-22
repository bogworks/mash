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
