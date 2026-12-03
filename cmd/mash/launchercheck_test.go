package main

import (
	"context"
	"errors"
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

const launcherPathDetail = "the plugin could not use its own mash, so it runs the\none on your PATH, which may be another release\nfix: restart the session to retry; if it stays, see\ndocs/troubleshooting.md (the launcher row)"
const launcherOKDetail = "the plugin runs its own mash, the release it was made for"

func TestLauncherCheck(t *testing.T) {
	for _, tc := range []struct {
		env, state, detail string
		shown              bool
	}{
		{"", "", "", false},
		{"managed", cmds.CheckOK, launcherOKDetail, true},
		{"override", cmds.CheckOK, "MASH_BIN: the plugin runs the mash file you named", true},
		{"path", cmds.CheckWarn, launcherPathDetail, true},
		{"other", cmds.CheckWarn, "the plugin's start script said an unknown value: other", true},
	} {
		injectLauncher(t, tc.env)
		injectPathMash(t, "", errors.New("not found"), false, "", nil)
		c, shown := launcherCheck()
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
		"                docs/troubleshooting.md (the launcher row)\ncreds     ok\n") || !strings.HasSuffix(r.out, "\n\n1 warning.\n") {
		t.Fatalf("path: %+v", r)
	}
	if s := runMash(env, "doctor", "--strict"); s.code != 1 {
		t.Fatalf("path, strict: %+v", s)
	}
	if j := runMash(env, "doctor", "--json"); !strings.Contains(j.out, `{"name":"launcher","state":"warn","detail":"the plugin could not use its own mash, so it runs the\none on your PATH, which may be another release\nfix: restart the session to retry; if it stays, see\ndocs/troubleshooting.md (the launcher row)","fix":null}`) {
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
		{"differs", "managed", nil, false, "mash v0.6.0 (abc1234)\n", nil, warn, "the plugin runs its own mash, 0.6.1, at\n/plugin/bin/mash\nthe `mash` you type in a shell is another copy, 0.6.0, at\n/x/mash\nfix: install 0.6.1 over it, as docs/install.md shows"},
		{"same version", "managed", nil, false, "mash v0.6.1 (abc1234)\n", nil, ok, launcherOKDetail},
		{"none on PATH", "managed", errors.New("not found"), false, "", nil, ok, launcherOKDetail},
		{"same file", "managed", nil, true, "mash v0.6.0 (abc1234)\n", nil, ok, launcherOKDetail},
		{"unreadable output", "managed", nil, false, "garbage", nil, ok, launcherOKDetail},
		{"run fails", "managed", nil, false, "", errors.New("boom"), ok, launcherOKDetail},
		{"override unchanged", "override", nil, false, "mash v0.6.0 (abc1234)\n", nil, ok, "MASH_BIN: the plugin runs the mash file you named"},
		{"path unchanged", "path", nil, false, "mash v0.6.0 (abc1234)\n", nil, warn, launcherPathDetail},
	} {
		injectLauncher(t, tc.env)
		injectPathMash(t, "/x/mash", tc.lookErr, tc.same, tc.out, tc.runErr)
		c, shown := launcherCheck()
		if !shown || c.State != tc.state || c.Detail != tc.detail || c.Fix != "" {
			t.Errorf("%s: %+v shown=%v", tc.name, c, shown)
		}
	}
}
