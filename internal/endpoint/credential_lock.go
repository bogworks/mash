package endpoint

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// credentialLockFile is the name, in the spool directory, of the lock that serializes the credential scans of one
// endpoint: it is created when missing and never removed.
const credentialLockFile = "credscan.lock"

// lockCredentialScan takes an exclusive advisory lock on credentialLockFile in the spool directory, polling every 10 ms,
// and returns the function that releases it. It gives up when ctx ends and returns ctx's error. When the lock file
// cannot be opened (the cursor is best effort, so is its lock) it returns a no-op release and no error.
func (e *Endpoint) lockCredentialScan(ctx context.Context) (func(), error) {
	noop := func() {}
	dir, err := SpoolDir(e.cfg)
	if err != nil || os.MkdirAll(dir, 0o700) != nil {
		return noop, nil
	}
	f, err := os.OpenFile(filepath.Join(dir, credentialLockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return noop, nil
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			f.Close()
			return noop, nil
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
