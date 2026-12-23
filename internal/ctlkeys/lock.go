package ctlkeys

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// lockName is the advisory lock file in the key directory that serializes the writers of the account JWT (account.go).
const lockName = "apply.lock"

// ErrLocked is the error of Lock when another holder keeps the lock past the wait.
var ErrLocked = errors.New("another mashctl command that writes the account JWT holds the key directory lock")

// ErrLockBusy is the error of LockFile when another holder keeps the lock past the wait.
var ErrLockBusy = errors.New("another process holds the lock")

// ErrApplyRunning is the error of Lock when the holder is a policy apply. errors.Is matches it to ErrLocked too.
var ErrApplyRunning error = applyRunning{}

type applyRunning struct{}

func (applyRunning) Error() string        { return "a policy apply is running" }
func (applyRunning) Is(target error) bool { return target == ErrLocked }

// applyHolder is what LockApply leaves in the lock file while it holds it, so a command that is refused can say why.
// The lock file may be a symlink, so these are the only bytes mashctl ever erases from it.
const applyHolder = "policy apply\n"

// LockApply is Lock for a policy apply: while it holds the lock, another Lock that gives up returns ErrApplyRunning.
// It writes its name only into an empty lock file. One with other content is left as it is, and the lock is held
// without a name: another Lock that gives up then returns ErrLocked.
func (a *Authority) LockApply(wait time.Duration) (unlock func(), err error) {
	f, unlock, err := a.lock(wait)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && fi.Size() == 0 {
		_, err = f.WriteAt([]byte(applyHolder), 0)
	}
	if err != nil {
		unlock()
		return nil, fmt.Errorf("mashctl: write the lock file: %w", err)
	}
	return unlock, nil
}

// Lock takes an exclusive advisory lock on <keydir>/apply.lock (0600), waiting up to wait for another holder, and
// returns the function that releases it. The lock covers appliers that share this key directory; it does nothing
// for copies of the keys on other hosts, and on platforms without flock it is a no-op.
func (a *Authority) Lock(wait time.Duration) (unlock func(), err error) {
	_, unlock, err = a.lock(wait)
	return unlock, err
}

// lock is Lock, and also returns the locked file. What is erased or written under the lock goes through that file,
// not through the path, which may name another file by then.
func (a *Authority) lock(wait time.Duration) (f *os.File, unlock func(), err error) {
	if _, err := checkDir(a.dir); err != nil {
		return nil, nil, err
	}
	path := filepath.Join(a.dir, lockName)
	f, unlock, err = lockFile(path, wait)
	if errors.Is(err, ErrLockBusy) {
		busy := ErrLocked
		if holder, rerr := os.ReadFile(path); rerr == nil && string(holder) == applyHolder {
			busy = ErrApplyRunning
		}
		return nil, nil, fmt.Errorf("%w (%s): wait for it to finish and run the command again", busy, path)
	}
	if err != nil {
		return nil, nil, err
	}
	// The holder before this one may have left its name behind. Anything else in the file is not ours to erase.
	holder, err := io.ReadAll(f)
	if err == nil && string(holder) == applyHolder {
		err = f.Truncate(0)
	}
	if err != nil {
		unlock()
		return nil, nil, fmt.Errorf("mashctl: write the lock file: %w", err)
	}
	return f, unlock, nil
}

// LockFile takes an exclusive advisory lock on the file at path, creating it 0600 if it is missing, waiting up to wait
// for another holder, and returns the function that releases it (safe to call once, on every exit path). The file is
// a regular file owned by the effective uid; a symlink is warned about and followed. The caller checks the
// directory. A holder that outlasts wait yields an error wrapping ErrLockBusy. On platforms without flock it is a
// no-op. It is the one locking scheme of the key store and of the files that share its custody.
func LockFile(path string, wait time.Duration) (unlock func(), err error) {
	_, unlock, err = lockFile(path, wait)
	return unlock, err
}

// afterLock runs once lockFile holds the lock; a test replaces it to change the path at that point.
var afterLock = func() {}

// lockFile is LockFile, and also returns the locked file, which unlock closes.
func lockFile(path string, wait time.Duration) (f *os.File, unlock func(), err error) {
	if li, lerr := os.Lstat(path); lerr == nil && li.Mode()&fs.ModeSymlink != 0 {
		warnLink(path, "lock file")
	}
	f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("mashctl: open the lock file %s: %w", path, err)
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("mashctl: the lock file %s is not a regular file", path)
	} else if err == nil {
		err = ownerErr(fi, path, "lock file")
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		ok, err := tryLock(f)
		if err != nil {
			f.Close()
			return nil, nil, fmt.Errorf("mashctl: lock %s: %w", path, err)
		}
		if ok {
			afterLock()
			return f, func() { unlockFile(f); f.Close() }, nil
		}
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, nil, fmt.Errorf("%w (%s)", ErrLockBusy, path)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// Dir is the key directory.
func (a *Authority) Dir() string { return a.dir }
