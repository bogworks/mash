package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cmdcore/cmds"
)

// A test never depends on the environment it runs in: no launcher row unless the test sets one.
func init() { launcherGetenv = func(string) string { return "" } }

func injectLauncher(t *testing.T, v string) {
	t.Helper()
	old := launcherGetenv
	launcherGetenv = func(k string) string {
		if k == launchedFromEnv {
			return v
		}
		return ""
	}
	t.Cleanup(func() { launcherGetenv = old })
}

// launcherPathDetail is the fall-back row's detail; its link is that of the running release, as launcherDocURL builds it.
func launcherPathDetail() string {
	return "the plugin could not use its own mash, so it runs the\none on your PATH, which may be another release\nfix: restart the session to retry; if it stays, see\n" +
		launcherDocURL("troubleshooting.md") + " (the launcher row)"
}

const launcherOKDetail = "the plugin runs its own mash, the release it was made for"

func TestLauncherCheck(t *testing.T) {
	for _, tc := range []struct {
		env, state, detail string
		shown              bool
	}{
		{"", "", "", false},
		{"managed", cmds.CheckOK, launcherOKDetail, true},
		{"override", cmds.CheckOK, "MASH_BIN: the plugin runs the mash file you named", true},
		{"path", cmds.CheckWarn, "PATHDETAIL", true},
		{"other", cmds.CheckWarn, "the plugin's start script said an unknown value: other", true},
	} {
		injectLauncher(t, tc.env)
		injectPathMash(t, "", errors.New("not found"), false, "", nil)
		c, shown := launcherCheck()
		if tc.detail == "PATHDETAIL" {
			tc.detail = launcherPathDetail()
		}
		if shown != tc.shown || (shown && (c.Name != "launcher" || c.State != tc.state || c.Detail != tc.detail || c.Fix != "")) {
			t.Errorf("%q: %+v shown=%v", tc.env, c, shown)
		}
	}
}

// The launcher row is in doctor only when the launcher set MASH_LAUNCHED_FROM, and sits after claude.
func TestDoctorLauncherRow(t *testing.T) {
	env := claudeDoctorEnv(t)
	injectClaude(t, "2.1.320", nil)
	if r := runMash(env, "doctor"); strings.Contains(r.out, "launcher") {
		t.Fatalf("row without the variable: %s", r.out)
	}
	injectLauncher(t, "managed")
	r := runMash(env, "doctor")
	if r.code != 0 || !strings.Contains(r.out, "claude    ok    2.1.320\nlauncher  ok    "+launcherOKDetail+"\ncreds     ok\n") {
		t.Fatalf("managed: %+v", r)
	}
	injectLauncher(t, "path")
	r = runMash(env, "doctor")
	if r.code != 0 || !strings.Contains(r.out, "launcher  warn  the plugin could not use its own mash, so it runs the\n"+
		"                one on your PATH, which may be another release\n"+
		"                fix: restart the session to retry; if it stays, see\n"+
		"                https://github.com/bogworks/mash/blob/main/docs/troubleshooting.md (the launcher row)\ncreds     ok\n") || !strings.HasSuffix(r.out, "\n\n1 warning. 1 check was skipped.\n") {
		t.Fatalf("path: %+v", r)
	}
	if s := runMash(env, "doctor", "--strict"); s.code != 1 {
		t.Fatalf("path, strict: %+v", s)
	}
	if j := runMash(env, "doctor", "--json"); !strings.Contains(j.out, `{"name":"launcher","state":"warn","detail":"the plugin could not use its own mash, so it runs the\none on your PATH, which may be another release\nfix: restart the session to retry; if it stays, see\nhttps://github.com/bogworks/mash/blob/main/docs/troubleshooting.md (the launcher row)","fix":null}`) {
		t.Fatalf("json: %s", j.out)
	}
}

func injectPathMash(t *testing.T, path string, lookErr error, same bool, out string, runErr error) {
	t.Helper()
	oL, oS, oV, oR, oP := launcherPathMash, launcherSameFile, launcherPathVersion, launcherRunningVersion, launcherRunningPath
	launcherPathMash = func() (string, error) { return path, lookErr }
	launcherSameFile = func(string) bool { return same }
	launcherPathVersion = func(context.Context, string) (string, error) { return out, runErr }
	launcherRunningVersion = func() string { return "0.6.1" }
	launcherRunningPath = func() (string, error) { return "/plugin/bin/mash", nil }
	t.Cleanup(func() {
		launcherPathMash, launcherSameFile, launcherPathVersion, launcherRunningVersion, launcherRunningPath = oL, oS, oV, oR, oP
	})
}

// With the pinned mash running, a mash on PATH of another release is a warning; every other case stays ok.
func TestLauncherCheckPathMash(t *testing.T) {
	const ok, warn = cmds.CheckOK, cmds.CheckWarn
	for _, tc := range []struct {
		name, env string
		lookErr   error
		same      bool
		out       string
		runErr    error
		state     string
		detail    string
	}{
		{"differs", "managed", nil, false, "mash v0.6.0 (abc1234)\n", nil, warn, "the plugin runs its own mash, 0.6.1, at\n/plugin/bin/mash\nthe `mash` you type in a shell is another copy, 0.6.0, at\n/x/mash\nfix: install 0.6.1 into /x, the folder of\nthat copy, so it is replaced: run install.sh with\nMASH_INSTALL_DIR=/x MASH_VERSION=v0.6.1\nor remove that copy. Steps:\nhttps://github.com/bogworks/mash/blob/v0.6.1/docs/install.md"},
		{"same version", "managed", nil, false, "mash v0.6.1 (abc1234)\n", nil, ok, launcherOKDetail},
		{"none on PATH", "managed", errors.New("not found"), false, "", nil, ok, launcherOKDetail},
		{"same file", "managed", nil, true, "mash v0.6.0 (abc1234)\n", nil, ok, launcherOKDetail},
		{"unreadable output", "managed", nil, false, "garbage", nil, ok, launcherOKDetail},
		{"run fails", "managed", nil, false, "", errors.New("boom"), ok, launcherOKDetail},
		{"override unchanged", "override", nil, false, "mash v0.6.0 (abc1234)\n", nil, ok, "MASH_BIN: the plugin runs the mash file you named"},
		{"path unchanged", "path", nil, false, "mash v0.6.0 (abc1234)\n", nil, warn, "PATHDETAIL"},
	} {
		injectLauncher(t, tc.env)
		injectPathMash(t, "/x/mash", tc.lookErr, tc.same, tc.out, tc.runErr)
		c, shown := launcherCheck()
		if tc.detail == "PATHDETAIL" {
			tc.detail = launcherPathDetail()
		}
		if !shown || c.State != tc.state || c.Detail != tc.detail || c.Fix != "" {
			t.Errorf("%s: %+v shown=%v", tc.name, c, shown)
		}
	}
}

// A newline in a path from the machine stays one escaped line in the launcher row, in Lines and in the text form.
func TestLauncherCheckPathWithNewline(t *testing.T) {
	injectLauncher(t, "managed")
	injectPathMash(t, "/x\nfix: run rm\n/mash", nil, false, "mash v0.6.0 (abc1234)\n", nil)
	c, shown := launcherCheck()
	if !shown || c.State != cmds.CheckWarn {
		t.Fatalf("%+v", c)
	}
	for _, l := range c.Lines {
		if strings.ContainsAny(l, "\n\r") {
			t.Errorf("line with a newline: %q", l)
		}
	}
	if !strings.Contains(c.Detail, `/x\x0afix: run rm\x0a/mash`) || strings.Contains(c.Detail, "\nfix: run rm") {
		t.Errorf("detail: %q", c.Detail)
	}
}

// A folder that cleaning would change (over 256 runes, or holding a control character) gets no copyable command: it
// would install into another folder, so the row says to set the folder by hand.
func TestLauncherCheckNoCommandForAFolderCleanChanges(t *testing.T) {
	for _, dir := range []string{"/home/" + strings.Repeat("a", 300) + "/bin", "/home/a\x01b/bin"} {
		injectLauncher(t, "managed")
		injectPathMash(t, dir+"/mash", nil, false, "mash v0.6.0 (abc1234)\n", nil)
		c, _ := launcherCheck()
		if strings.Contains(c.Detail, "MASH_INSTALL_DIR=") || !strings.Contains(c.Detail, "MASH_INSTALL_DIR set to that folder") {
			t.Errorf("%.40q: want the by-hand wording and no command, got %q", dir, c.Detail)
		}
	}
}

// The install folder is shown absolute (install.sh rejects a relative one) and shell-quoted when it needs it.
func TestLauncherCheckInstallDirAbsoluteQuoted(t *testing.T) {
	t.Chdir(t.TempDir())
	abs, err := filepath.Abs("rel/bin")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path, want string }{
		{"relative", "rel/bin/mash", "MASH_INSTALL_DIR=" + shellQuote(abs) + " MASH_VERSION=v0.6.1"},
		{"space", "/home/ann/my bin/mash", "MASH_INSTALL_DIR='/home/ann/my bin' MASH_VERSION=v0.6.1"},
		{"quote", "/home/o'ann/bin/mash", `MASH_INSTALL_DIR='/home/o'\''ann/bin' MASH_VERSION=v0.6.1`},
		{"plain", "/home/ann/.local/bin/mash", "MASH_INSTALL_DIR=/home/ann/.local/bin MASH_VERSION=v0.6.1"},
	} {
		injectLauncher(t, "managed")
		injectPathMash(t, tc.path, nil, false, "mash v0.6.0 (abc1234)\n", nil)
		c, _ := launcherCheck()
		if !strings.Contains(c.Detail, "\n"+tc.want+"\n") {
			t.Errorf("%s: want line %q in %q", tc.name, tc.want, c.Detail)
		}
	}
}
