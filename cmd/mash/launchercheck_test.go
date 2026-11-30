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

func TestLauncherCheck(t *testing.T) {
	for _, tc := range []struct {
		env, state, detail string
		shown              bool
	}{
		{"", "", "", false},
		{"managed", cmds.CheckOK, "pinned mash", true},
		{"override", cmds.CheckOK, "MASH_BIN", true},
		{"path", cmds.CheckWarn, "mash from PATH, not the pinned one", true},
		{"other", cmds.CheckWarn, "the launcher said an unknown value: other", true},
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
	if r.code != 0 || !strings.Contains(r.out, "claude    ok    2.1.320\nlauncher  ok    pinned mash\ncreds     ok\n") {
		t.Fatalf("managed: %+v", r)
	}
	injectLauncher(t, "path")
	r = runMash(env, "doctor")
	if r.code != 0 || !strings.Contains(r.out, "launcher  warn  mash from PATH, not the pinned one\ncreds     ok\n") || !strings.HasSuffix(r.out, "\n\n1 warning.\n") {
		t.Fatalf("path: %+v", r)
	}
	if s := runMash(env, "doctor", "--strict"); s.code != 1 {
		t.Fatalf("path, strict: %+v", s)
	}
	if j := runMash(env, "doctor", "--json"); !strings.Contains(j.out, `{"name":"launcher","state":"warn","detail":"mash from PATH, not the pinned one","fix":null}`) {
		t.Fatalf("json: %s", j.out)
	}
}

func injectPathMash(t *testing.T, path string, lookErr error, same bool, out string, runErr error) {
	t.Helper()
	oL, oS, oV, oR := launcherPathMash, launcherSameFile, launcherPathVersion, launcherRunningVersion
	launcherPathMash = func() (string, error) { return path, lookErr }
	launcherSameFile = func(string) bool { return same }
	launcherPathVersion = func(context.Context, string) (string, error) { return out, runErr }
	launcherRunningVersion = func() string { return "0.6.1" }
	t.Cleanup(func() {
		launcherPathMash, launcherSameFile, launcherPathVersion, launcherRunningVersion = oL, oS, oV, oR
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
		{"differs", "managed", nil, false, "mash v0.6.0 (abc1234)\n", nil, warn, "pinned mash 0.6.1; mash on PATH is 0.6.0"},
		{"same version", "managed", nil, false, "mash v0.6.1 (abc1234)\n", nil, ok, "pinned mash"},
		{"none on PATH", "managed", errors.New("not found"), false, "", nil, ok, "pinned mash"},
		{"same file", "managed", nil, true, "mash v0.6.0 (abc1234)\n", nil, ok, "pinned mash"},
		{"unreadable output", "managed", nil, false, "garbage", nil, ok, "pinned mash"},
		{"run fails", "managed", nil, false, "", errors.New("boom"), ok, "pinned mash"},
		{"override unchanged", "override", nil, false, "mash v0.6.0 (abc1234)\n", nil, ok, "MASH_BIN"},
		{"path unchanged", "path", nil, false, "mash v0.6.0 (abc1234)\n", nil, warn, "mash from PATH, not the pinned one"},
	} {
		injectLauncher(t, tc.env)
		injectPathMash(t, "/x/mash", tc.lookErr, tc.same, tc.out, tc.runErr)
		c, shown := launcherCheck()
		if !shown || c.State != tc.state || c.Detail != tc.detail || c.Fix != "" {
			t.Errorf("%s: %+v shown=%v", tc.name, c, shown)
		}
	}
}
