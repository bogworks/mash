package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/config"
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
	// launcherRunningPath is the file of the running mash.
	launcherRunningPath = os.Executable
	// launcherRunningVersion is the version of the running mash.
	launcherRunningVersion = endpoint.CurrentVersion
)

// mashVersionRE is the version in `mash --version`: "mash v0.6.1 (abc1234)".
var mashVersionRE = regexp.MustCompile(`^mash v(\S+)`)

// pathMashDiffers returns the path and the version of the mash on PATH when it is a different release from the running
// one. It is silent (false) when there is no mash on PATH, it is the running file, or its version cannot be read.
func pathMashDiffers() (path, version string, differs bool) {
	path, err := launcherPathMash()
	if err != nil || launcherSameFile(path) {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), claudeVersionTimeout)
	defer cancel()
	out, err := launcherPathVersion(ctx, path)
	m := mashVersionRE.FindStringSubmatch(out)
	if err != nil || m == nil || m[1] == launcherRunningVersion() {
		return "", "", false
	}
	return path, m[1], true
}

// setLauncherLines sets the row's lines. Lines is what the text form lays out, one under the detail column each, and
// Detail is the same lines joined by newlines, for JSON. Only a caller that built every line, cleaning each value from
// the machine itself, may set Lines: a Detail alone is always printed as one line.
func setLauncherLines(c *cmds.HealthCheck, state string, lines ...string) {
	c.State, c.Lines, c.Detail = state, lines, strings.Join(lines, "\n")
}

// launcherDocURL is the address of a page in docs/, as of the running release (the main branch for an unstamped build),
// so it opens from anywhere.
func launcherDocURL(page string) string {
	ref := "main"
	if v := launcherRunningVersion(); v != endpoint.DevVersion {
		ref = "v" + v
	}
	return "https://github.com/bogworks/mash/blob/" + ref + "/docs/" + page
}

// shellSafeRE matches a word a shell takes literally, so a common path such as /home/ann/.local/bin stays unquoted.
var shellSafeRE = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellQuote returns s as one shell word: unchanged when it has only safe characters, else in single quotes with each
// embedded single quote closed, escaped and reopened (quote, backslash, quote, quote).
func shellQuote(s string) string {
	if shellSafeRE.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// launcherCheck is the launcher row: which mash the plugin's launcher (its start script) ran. It is shown only when the
// launcher set MASH_LAUNCHED_FROM. A mash from PATH is a warning: the plugin could not use its own copy. When the
// plugin's own mash runs and the mash on PATH is a different release, that is a warning too: a shell's `mash` is not the
// one the plugin runs. No fix is given in Fix, as none is a command of ours (see docs/troubleshooting.md); the words say
// what to do instead. Lines has the text form's lines, each under 64 columns apart from a path or a link.
func launcherCheck() (cmds.HealthCheck, bool) {
	c := cmds.HealthCheck{Name: cmds.CheckLauncher}
	switch v := launcherGetenv(launchedFromEnv); v {
	case "":
		return c, false
	case "managed":
		c.State, c.Detail = cmds.CheckOK, "the plugin runs its own mash, the release it was made for"
		if path, other, differs := pathMashDiffers(); differs {
			ver := launcherRunningVersion()
			self, err := launcherRunningPath()
			if err != nil {
				self = "(unknown)"
			}
			// install.sh takes an absolute folder only; PATH may hold a relative one
			var intoLine, varLine string
			// and a command is shown only when cleaning leaves the folder as it is (it cuts long paths and escapes control
			// characters), so a copied command never names another folder
			if dir, err := filepath.Abs(filepath.Dir(path)); err == nil && config.Clean(dir) == dir {
				q := shellQuote(config.Clean(dir))
				intoLine = "fix: install " + config.Clean(ver) + " into " + q + ", the folder of"
				varLine = "MASH_INSTALL_DIR=" + q + " MASH_VERSION=v" + config.Clean(ver)
			} else {
				intoLine = "fix: install " + config.Clean(ver) + " into the folder of"
				varLine = "MASH_VERSION=v" + config.Clean(ver) + " and MASH_INSTALL_DIR set to that folder"
			}
			// each value from the machine is cleaned on its own, so a newline in a path stays one escaped line
			setLauncherLines(&c, cmds.CheckWarn,
				"the plugin runs its own mash, "+config.Clean(ver)+", at",
				config.Clean(self),
				"the `mash` you type in a shell is another copy, "+config.Clean(other)+", at",
				config.Clean(path),
				intoLine,
				"that copy, so it is replaced: run install.sh with",
				varLine,
				"or remove that copy. Steps:",
				launcherDocURL("install.md"))
		}
	case "override":
		c.State, c.Detail = cmds.CheckOK, "MASH_BIN: the plugin runs the mash file you named"
	case "path":
		setLauncherLines(&c, cmds.CheckWarn,
			"the plugin could not use its own mash, so it runs the",
			"one on your PATH, which may be another release",
			"fix: restart the session to retry; if it stays, see",
			launcherDocURL("troubleshooting.md")+" (the launcher row)")
	default:
		c.State, c.Detail = cmds.CheckWarn, "the plugin's start script said an unknown value: "+v
	}
	return c, true
}
