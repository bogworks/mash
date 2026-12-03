//go:build unix

package main

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// sysGetsid is the session id of this process.
func sysGetsid() (int, error) { return unix.Getsid(0) }

// sysSessionIdentity is the boot id and the start time of the session leader sid, joined by "/". Where /proc does not
// have them (not Linux) or the leader is gone, it is "".
func sysSessionIdentity(sid int) string {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(sid) + "/stat")
	if err != nil {
		return ""
	}
	start, err := statStartTime(string(stat))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(boot)) + "/" + start
}
