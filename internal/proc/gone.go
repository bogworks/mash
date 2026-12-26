// Package proc tells whether a process still runs.
package proc

import (
	"errors"
	"strconv"
	"syscall"
)

// Gone is conservative: it says gone only when sure. A pid that does not parse, or is <= 1, is not gone.
// kill(pid, 0) ESRCH means gone; success or EPERM means a process exists, unless it is a zombie (exited, not reaped). That process is a reused pid only when the
// caller has a recorded start time (Start) and the pid's current start time is readable and differs. Without a start, or
// with a start that cannot be read, it is live: the process name is not consulted (codex H1 on #44).
func Gone(pid, start string) bool {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 1 {
		return false
	}
	if err := syscall.Kill(n, 0); err != nil {
		return errors.Is(err, syscall.ESRCH)
	}
	if zombie(n) {
		return true // exited, not yet reaped: no longer a holder
	}
	if start == "" {
		return false
	}
	cur, err := Start(n)
	return err == nil && cur != start
}

// PIDGone reports whether the process pid no longer exists, by the same conservative check a lease's holder gets
// (Gone): ESRCH or a zombie is gone, anything uncertain is live.
func PIDGone(pid int) bool { return Gone(strconv.Itoa(pid), "") }
