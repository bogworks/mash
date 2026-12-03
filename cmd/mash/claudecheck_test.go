package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/host"
)

// injectClaude makes the claude row see a claude that prints out (or fails with err); it undoes itself after the test.
func injectClaude(t *testing.T, out string, err error) {
	t.Helper()
	oldLook, oldRun := claudeLookPath, claudeVersionOutput
	claudeLookPath = func() (string, error) { return "/fake/claude", nil }
	claudeVersionOutput = func(context.Context, string) (string, error) { return out, err }
	t.Cleanup(func() { claudeLookPath, claudeVersionOutput = oldLook, oldRun })
}

func TestParseVersion(t *testing.T) {
	for in, want := range map[string]struct {
		v  [3]int
		ok bool
	}{
		"2.1.320 (Claude Code)": {[3]int{2, 1, 320}, true},
		"v2.1.0":                {[3]int{2, 1, 0}, true},
		"claude 10.20.30\n":     {[3]int{10, 20, 30}, true},
		"garbage":               {[3]int{}, false},
		"2.1":                   {[3]int{}, false},
		"":                      {[3]int{}, false},
	} {
		if v, ok := parseVersion(in); v != want.v || ok != want.ok {
			t.Errorf("parseVersion(%q) = %v, %v", in, v, ok)
		}
	}
}

func TestClaudeCheckCases(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		err       error
		missing   bool
		state     string
		detail    string
	}{
		{"recent enough", "2.1.320 (Claude Code)\n", nil, false, "ok", "2.1.320"},
		{"at the minimum", "2.1.312 (Claude Code)", nil, false, "ok", "2.1.312"},
		{"older", "2.1.300 (Claude Code)", nil, false, "fail", "2.1.300 is below the tested " + host.MinClaudeCode},
		{"older minor", "2.0.999", nil, false, "fail", "2.0.999 is below the tested " + host.MinClaudeCode},
		{"newer", "2.9.0 (Claude Code)", nil, false, "warn", "2.9.0 is above the tested " + host.TestedClaudeSeries},
		{"next series", "2.2.0", nil, false, "warn", "2.2.0 is above the tested " + host.TestedClaudeSeries},
		{"later major", "3.0.0", nil, false, "warn", "3.0.0 is above the tested " + host.TestedClaudeSeries},
		{"none on PATH", "", nil, true, "skip", "no claude command found"},
		{"run fails", "", errors.New("boom"), false, "warn", "the version of claude could not be read"},
		{"nothing parseable", "hello", nil, false, "warn", "the version of claude could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			injectClaude(t, tc.out, tc.err)
			if tc.missing {
				claudeLookPath = func() (string, error) { return "", exec.ErrNotFound }
			}
			c := claudeCheck(context.Background())
			if c.Name != "claude" || c.State != tc.state || c.Detail != tc.detail || c.Fix != "" {
				t.Fatalf("%+v", c)
			}
		})
	}
}

// The two literal bounds are stated in the doctor's words only through the constants, and the compatibility page says them too.
func TestCompatibilityPageStatesClaudeBounds(t *testing.T) {
	b, err := os.ReadFile("../../docs/compatibility.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{host.MinClaudeCode, host.TestedClaudeSeries} {
		if !strings.Contains(string(b), want) {
			t.Errorf("docs/compatibility.md does not contain %q", want)
		}
	}
}

func claudeDoctorEnv(t *testing.T) map[string]string {
	w := tlsWorld(t, "a")
	return strictEnv(w, "a", nil)
}

func TestDoctorClaudeRow(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		row       string
		code      int
		strict    int
		summary   string
	}{
		{"ok", "2.1.320 (Claude Code)", "claude    ok    2.1.320\n", 0, 0, "No problems. 1 check was skipped."},
		{"fail", "2.1.300", "claude    FAIL  2.1.300 is below the tested 2.1.312\n", 1, 1, "1 problem."},
		{"warn", "2.9.0", "claude    warn  2.9.0 is above the tested 2.1\n", 0, 1, "1 warning. 1 check was skipped."},
		{"unreadable", "nope", "claude    warn  the version of claude could not be read\n", 0, 1, "1 warning. 1 check was skipped."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := claudeDoctorEnv(t)
			injectClaude(t, tc.out, nil)
			r := runMash(env, "doctor")
			if r.code != tc.code || r.errs != "" || !strings.Contains(r.out, "config    ok\n"+tc.row+"creds     ok\n") || !strings.HasSuffix(r.out, "\n\n"+tc.summary+"\n") {
				t.Fatalf("doctor: %+v", r)
			}
			if s := runMash(env, "doctor", "--strict"); s.code != tc.strict {
				t.Fatalf("doctor --strict: %+v", s)
			}
			j := runMash(env, "doctor", "--json")
			if j.code != tc.code || !strings.Contains(j.out, `{"name":"claude","state":"`) {
				t.Fatalf("doctor --json: %+v", j)
			}
		})
	}
}

func TestDoctorClaudeRowJSONAndSkip(t *testing.T) {
	env := claudeDoctorEnv(t)
	injectClaude(t, "2.1.300 (Claude Code)", nil)
	j := runMash(env, "doctor", "--json")
	if !strings.Contains(j.out, `{"name":"claude","state":"fail","detail":"2.1.300 is below the tested 2.1.312","fix":null}`) {
		t.Fatalf("%s", j.out)
	}
	claudeLookPath = func() (string, error) { return "", exec.ErrNotFound }
	j = runMash(env, "doctor", "--json")
	if !strings.Contains(j.out, `{"name":"claude","state":"skip","detail":"no claude command found","fix":null}`) || j.code != 0 {
		t.Fatalf("%+v", j)
	}
}

// injectClaudeSpies makes any look up or run of claude fail the test, and counts them.
func injectClaudeSpies(t *testing.T) *int {
	t.Helper()
	n := new(int)
	oldLook, oldRun := claudeLookPath, claudeVersionOutput
	claudeLookPath = func() (string, error) { *n++; t.Error("claude was looked up"); return "", exec.ErrNotFound }
	claudeVersionOutput = func(context.Context, string) (string, error) { *n++; t.Error("claude was run"); return "", nil }
	t.Cleanup(func() { claudeLookPath, claudeVersionOutput = oldLook, oldRun })
	return n
}

// The checks behind status never look for claude (ADR 0169): not at a shell, not in a session (the status tool); only
// the ClaudeCheck of the doctor path does.
func TestStatusNeverLooksForClaude(t *testing.T) {
	n := injectClaudeSpies(t)
	cfg := config.Config{}
	for _, name := range []string{"shell", "session"} {
		var rep cmds.HealthReport
		var err error
		if name == "shell" {
			rep, err = (&cliSvc{cfg: cfg, cfgErr: errors.New("no config")}).Health(context.Background())
		} else {
			rep, err = sessionSvc{src: &statusSource{cfg: cfg, cfgErr: errors.New("no config")}}.Health(context.Background())
		}
		_ = err
		for _, c := range rep.Checks {
			if c.Name == cmds.CheckClaude {
				t.Errorf("%s: status rows include claude", name)
			}
		}
	}
	// status as the tool: sessionSvc is the service of the status tool
	env := func(context.Context) (*cmdcore.Env, error) {
		return &cmdcore.Env{Svc: sessionSvc{src: &statusSource{cfgErr: errors.New("no config")}}}, nil
	}
	if _, _, err := cmdcore.MCPTool(cmds.Status, env).CallStructured(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Logf("status tool: %v", err)
	}
	if *n != 0 {
		t.Fatalf("status looked for claude %d times", *n)
	}
}

func TestDoctorPathChecksClaude(t *testing.T) {
	injectClaude(t, "2.1.320 (Claude Code)", nil)
	for name, got := range map[string]cmds.HealthCheck{
		"shell":   (&cliSvc{}).ClaudeCheck(context.Background()),
		"session": sessionSvc{}.ClaudeCheck(context.Background()),
	} {
		if got.Name != "claude" || got.State != "ok" || got.Detail != "2.1.320" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A claude that leaves a child holding stdout open does not hold the doctor past the timeout plus the wait delay.
func TestClaudeVersionOutputBoundedByHeldStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	script := filepath.Join(t.TempDir(), "claude")
	// the sleep inherits stdout and ends on its own after 5 s
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 5 &\necho 2.1.320\nwait\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := claudeVersionOutput(ctx, script)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("returned after %v (err %v), want within the timeout plus the wait delay", d, err)
	}
}

func TestClaudeCheckLookupErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		state  string
		detail string
	}{
		{"not found", &exec.Error{Name: "claude", Err: exec.ErrNotFound}, "skip", "no claude command found"},
		{"found but not executable", &exec.Error{Name: "claude", Err: os.ErrPermission}, "warn", "the version of claude could not be read"},
		{"found in the current directory", &exec.Error{Name: "claude", Err: exec.ErrDot}, "warn", "the version of claude could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			injectClaudeSpiesRun(t)
			claudeLookPath = func() (string, error) { return "", tc.err }
			c := claudeCheck(context.Background())
			if c.State != tc.state || c.Detail != tc.detail || c.Fix != "" {
				t.Fatalf("%+v", c)
			}
		})
	}
}

// injectClaudeSpiesRun fails the test if claude is run, and restores both variables afterwards.
func injectClaudeSpiesRun(t *testing.T) {
	t.Helper()
	oldLook, oldRun := claudeLookPath, claudeVersionOutput
	claudeVersionOutput = func(context.Context, string) (string, error) { t.Error("claude was run"); return "", nil }
	t.Cleanup(func() { claudeLookPath, claudeVersionOutput = oldLook, oldRun })
}
