//go:build !unix

package main

import "errors"

// epCannotLock is why epLock cannot lock on this platform.
func epCannotLock() error { return errors.New("reissue locking needs a unix system") }

// epLock cannot lock on this platform.
func epLock(path string) (unlock func(), err error) {
	return nil, epCannotLock()
}
