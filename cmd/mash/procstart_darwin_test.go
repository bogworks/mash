package main

import (
	"fmt"
	"testing"

	"golang.org/x/sys/unix"
)

// startOf is pid's start time, read from the OS, in the form the lease holds it.
func startOf(t *testing.T, pid int) (string, bool) {
	t.Helper()
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		t.Fatal(err)
	}
	s := k.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", s.Sec, s.Usec), true
}
