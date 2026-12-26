package proc

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestHolderGone(t *testing.T) {
	if !Gone(deadPID(t), "") {
		t.Error("an exited child must be gone")
	}
	pid, start := liveChild(t)
	if Gone(pid, start) {
		t.Error("a live process with the recorded start, whatever its name, must not be gone")
	}
	if !Gone(pid, start+"1") {
		t.Error("a live pid with a different start is a reused pid, so gone")
	}
	if Gone(pid, "") {
		t.Error("a lease with no start and a live pid must not be gone")
	}
	for _, bad := range []string{"", "abc", "0", "1", "-5"} {
		if Gone(bad, "x") {
			t.Errorf("pid %q must not be gone", bad)
		}
	}
}

// deadPID is the pid of a process that ran and was waited for, so it is gone.
func deadPID(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Skipf("cannot run true: %v", err)
	}
	return fmt.Sprint(cmd.Process.Pid)
}

// liveChild starts a process that outlives the test body and returns its pid and real start time. It is copied to a
// name that is not "mash", the H1 case.
func liveChild(t *testing.T) (string, string) {
	t.Helper()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep")
	}
	bin := filepath.Join(t.TempDir(), "notmash")
	b, err := os.ReadFile(sleep)
	if err != nil || os.WriteFile(bin, b, 0o755) != nil {
		t.Skip("cannot copy sleep")
	}
	cmd := exec.Command(bin, "60")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	start, err := Start(cmd.Process.Pid)
	if err != nil {
		t.Skipf("no start time: %v", err)
	}
	return fmt.Sprint(cmd.Process.Pid), start
}

func TestProcStart(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		if _, err := Start(os.Getpid()); err == nil {
			t.Error("want an error where the start time is unknown")
		}
		return
	}
	a, err := Start(os.Getpid())
	if err != nil || a == "" {
		t.Fatalf("Start: %q %v", a, err)
	}
	if b, _ := Start(os.Getpid()); a != b {
		t.Errorf("unstable: %q then %q", a, b)
	}
	if _, err := Start(1 << 30); err == nil {
		t.Error("want an error for a missing pid")
	}
}
