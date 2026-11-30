package main

import (
	"context"
	"os"
	"os/exec"
	"regexp"

	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/endpoint"
)

// launchedFromEnv is set by the plugin's launcher (plugin/scripts/mash) just before it execs mash.
const launchedFromEnv = "MASH_LAUNCHED_FROM"

// launcherGetenv reads the environment; tests replace it.
var launcherGetenv = os.Getenv

// The lookup, the same-file test and the run are variables so tests inject fakes: a test never depends on a mash on
// PATH.
var (
	// launcherPathMash is the path of the mash on PATH, or an error when none is.
	launcherPathMash = func() (string, error) { return exec.LookPath("mash") }
	// launcherSameFile reports whether path is the running binary.
	launcherSameFile = func(path string) bool {
		self, err := os.Executable()
		if err != nil {
			return false
		}
		a, err := os.Stat(self)
		if err != nil {
			return false
		}
		b, err := os.Stat(path)
		return err == nil && os.SameFile(a, b)
	}
	// launcherPathVersion is what `<path> --version` prints.
	launcherPathVersion = func(ctx context.Context, path string) (string, error) {
		cmd := exec.CommandContext(ctx, path, "--version")
		cmd.WaitDelay = claudeVersionWaitDelay
		out, err := cmd.Output()
		return string(out), err
	}
	// launcherRunningVersion is the version of the running mash.
	launcherRunningVersion = endpoint.CurrentVersion
)

// mashVersionRE is the version in `mash --version`: "mash v0.6.1 (abc1234)".
var mashVersionRE = regexp.MustCompile(`^mash v(\S+)`)

// pathMashDiffers returns the version of the mash on PATH when it is a different release from the running one. It is
// silent (false) when there is no mash on PATH, it is the running file, or its version cannot be read.
func pathMashDiffers() (string, bool) {
	path, err := launcherPathMash()
	if err != nil || launcherSameFile(path) {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), claudeVersionTimeout)
	defer cancel()
	out, err := launcherPathVersion(ctx, path)
	m := mashVersionRE.FindStringSubmatch(out)
	if err != nil || m == nil || m[1] == launcherRunningVersion() {
		return "", false
	}
	return m[1], true
}

// launcherCheck is the launcher row: which mash the plugin's launcher ran. It is shown only when the launcher set
// MASH_LAUNCHED_FROM. A mash from PATH is a warning: the pin in mash.pins did not decide which mash runs. No fix is
// given, as none is a command of ours (see docs/troubleshooting.md). When the pinned mash runs and the mash on PATH is
// a different release, that is a warning too: a shell's `mash` is not the one the plugin runs.
func launcherCheck() (cmds.HealthCheck, bool) {
	c := cmds.HealthCheck{Name: cmds.CheckLauncher}
	switch v := launcherGetenv(launchedFromEnv); v {
	case "":
		return c, false
	case "managed":
		c.State, c.Detail = cmds.CheckOK, "pinned mash"
		if other, differs := pathMashDiffers(); differs {
			c.State, c.Detail = cmds.CheckWarn, "pinned mash "+launcherRunningVersion()+"; mash on PATH is "+other
		}
	case "override":
		c.State, c.Detail = cmds.CheckOK, "MASH_BIN"
	case "path":
		c.State, c.Detail = cmds.CheckWarn, "mash from PATH, not the pinned one"
	default:
		c.State, c.Detail = cmds.CheckWarn, "the launcher said an unknown value: "+v
	}
	return c, true
}
