package proc

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// Start is pid's start time as sec.usec (sysctl kern.proc.pid).
func Start(pid int) (string, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	t := k.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", t.Sec, t.Usec), nil
}

// zombie is unknown on this OS: no process is judged a zombie.
func zombie(pid int) bool { return false }
