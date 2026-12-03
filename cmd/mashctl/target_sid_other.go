//go:build !unix

package main

import "errors"

// sysGetsid has no answer here, so the warnings print every time.
func sysGetsid() (int, error) { return 0, errors.New("no session id on this platform") }

// sysSessionIdentity has no answer here either.
func sysSessionIdentity(int) string { return "" }
