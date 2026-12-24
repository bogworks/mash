//go:build unix

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"
)

// epCannotLock is why epLock cannot lock on this platform: nil here.
func epCannotLock() error { return nil }

// epLock takes an advisory lock (flock) on the file at path, creating it when needed. The kernel releases the lock when
// the process ends, so a killed run leaves nothing to remove. The file is never deleted: removing a flock file races.
// A lock that is held is retried every 50 ms for epLockWait, then errEpBusy. A directory at path is a lock of an older
// mash: errEpOldLock. After taking the lock one line, "pid=N host=H start=S", is written for the refusal message of a
// waiting run; nothing is decided from it. The line goes only into a file that is empty or holds one such line and
// nothing else: any other file at path (a Gemfile.lock beside --out Gemfile, or the target of a link) is locked and left as it is.
func epLock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		if errors.Is(err, syscall.EISDIR) {
			return nil, errEpOldLock
		}
		return nil, err
	}
	deadline := time.Now().Add(epLockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			f.Close()
			return nil, err
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errEpBusy
		}
		time.Sleep(50 * time.Millisecond)
	}
	// io.EOF says the whole file is in head; a longer file is not one line of mash's.
	head := make([]byte, 512)
	if n, err := f.ReadAt(head, 0); err == io.EOF && (n == 0 || epLockLine.Match(head[:n])) {
		host, _ := os.Hostname()
		f.Truncate(0)
		f.WriteAt([]byte(fmt.Sprintf("pid=%d host=%s start=%d\n", os.Getpid(), host, time.Now().Unix())), 0)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
