//go:build unix

package main

import "golang.org/x/sys/unix"

// sysGetsid is the session id of this process.
func sysGetsid() (int, error) { return unix.Getsid(0) }
