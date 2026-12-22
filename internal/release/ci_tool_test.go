package release

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// runCITool runs scripts/ci-tool with a tool directory holding "staticcheck" (when version is not empty) and a stand-in
// `go` whose `version -m` reports the command path example.com/m/cmd/staticcheck and that version, so the test needs neither the runners' tools nor the network.
func runCITool(t *testing.T, version string, args ...string) (string, int) {
	t.Helper()
	return runCIToolGo(t, version, `printf '%s: go1.27.2\n\tpath\texample.com/m/cmd/staticcheck\n\tmod\texample.com/m\t`+version+`\th1:x=\n' "$3"`, args...)
}

// runCIToolGo is runCITool with the stand-in `go` script given.
func runCIToolGo(t *testing.T, version, goScript string, args ...string) (string, int) {
	t.Helper()
	tools, fake := t.TempDir(), t.TempDir()
	write := func(path, body string) {
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if version != "" {
		write(filepath.Join(tools, "staticcheck"), `echo "ran: $*"`+"\n")
	}
	write(filepath.Join(fake, "go"), goScript+"\n")
	cmd := exec.Command("bash", append([]string{"../../scripts/ci-tool"}, args...)...)
	cmd.Env = []string{"PATH=" + fake + string(os.PathListSeparator) + os.Getenv("PATH"), "MASH_CI_TOOLS_DIR=" + tools}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(out), 0
}

func TestCITool_runsOnlyThePinnedVersion(t *testing.T) {
	t.Parallel()
	const pin = "example.com/m@v0.8.2"

	out, code := runCITool(t, "v0.8.2", "staticcheck", pin, "-tags", "policy", "./...")
	if code != 0 || !strings.Contains(out, "ran: -tags policy ./...") {
		t.Errorf("match: exit %d, output:\n%s", code, out)
	}
	out, code = runCITool(t, "v0.8.2", "--check", "staticcheck", pin)
	if code != 0 || strings.Contains(out, "ran:") {
		t.Errorf("check mode: exit %d, it must not run the tool:\n%s", code, out)
	}

	for _, tc := range []struct{ name, version, pin, found string }{
		{"missing tool", "", pin, "found no executable file there"},
		{"wrong version", "v0.8.1", pin, "found version v0.8.1"},
		{"wrong module", "v0.8.2", "example.com/other@v0.8.2", "found a binary with no version of module example.com/other"},
	} {
		for _, mode := range [][]string{{"staticcheck", tc.pin, "./..."}, {"--check", "staticcheck", tc.pin}} {
			out, code := runCITool(t, tc.version, mode...)
			if code == 0 || strings.Contains(out, "ran:") {
				t.Errorf("%s %v: exit %d, output:\n%s", tc.name, mode, code, out)
			}
			for _, want := range []string{"::error::", "wanted staticcheck", tc.found, "ask operations"} {
				if !strings.Contains(out, want) {
					t.Errorf("%s %v: output lacks %q:\n%s", tc.name, mode, want, out)
				}
			}
		}
	}
}

// Another command of the pinned module at the pinned version is not the tool.
func TestCITool_refusesAnotherCommandOfTheModule(t *testing.T) {
	t.Parallel()
	const goScript = `printf '%s: go1.27.2\n\tpath\texample.com/m/cmd/structlayout\n\tmod\texample.com/m\tv0.8.2\th1:x=\n' "$3"`
	const want = "found a binary of command example.com/m/cmd/structlayout, not example.com/m/cmd/staticcheck"
	for _, mode := range [][]string{{"staticcheck", "example.com/m@v0.8.2"}, {"--check", "staticcheck", "example.com/m@v0.8.2"}} {
		out, code := runCIToolGo(t, "v0.8.2", goScript, mode...)
		if code == 0 || strings.Contains(out, "ran:") || !strings.Contains(out, want) {
			t.Errorf("%v: exit %d, output:\n%s", mode, code, out)
		}
	}
}

// A multi-line `go version -m` failure stays in the one-line annotation.
func TestCITool_errorIsOneLine(t *testing.T) {
	t.Parallel()
	out, code := runCIToolGo(t, "v0.8.2", "echo first; echo second; exit 1", "staticcheck", "example.com/m@v0.8.2")
	if code == 0 || strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "::error::") || !strings.Contains(out, "first second") {
		t.Errorf("exit %d, output:\n%q", code, out)
	}
}

// No workflow fetches staticcheck or govulncheck.
func TestWorkflows_lintToolsAreNeverFetched(t *testing.T) {
	t.Parallel()
	fetch := regexp.MustCompile(`go\s+(run|install)\s[^\n]*(staticcheck|govulncheck)@`)
	for file, w := range all(t) {
		for name, j := range w.Jobs {
			for _, st := range j.Steps {
				if fetch.MatchString(st.Run) {
					t.Errorf("%s/%s: step fetches a tool; use scripts/ci-tool: %q", file, name, st.Run)
				}
			}
		}
	}
}

// Every scan is there, with its pinned version and arguments, and fails its job or not as intended: conformance only lists
// findings, so its separate --check step is what fails on a missing or wrong tool.
func TestWorkflows_lintScansRunPinned(t *testing.T) {
	t.Parallel()
	const (
		staticcheck = "scripts/ci-tool staticcheck honnef.co/go/tools@v0.8.2 ./..."
		policy      = "scripts/ci-tool staticcheck honnef.co/go/tools@v0.8.2 -tags policy ./cmd/mashctl/ ./internal/policycheck/ ./internal/features/"
	)
	for _, tc := range []struct {
		file, job, run string
		tolerated      bool
	}{
		{"lint.yml", "lint", staticcheck, false},
		{"lint.yml", "lint", policy, false},
		{"ci.yml", "conformance", "scripts/ci-tool --check staticcheck honnef.co/go/tools@v0.8.2", false},
		{"ci.yml", "conformance", staticcheck, true},
		{"ci.yml", "conformance", policy, true},
		{"security.yml", "govulncheck", "scripts/ci-tool govulncheck golang.org/x/vuln@v1.9.0 ./...", false},
	} {
		j := load(t, tc.file).Jobs[tc.job]
		if j.ContinueOnError != nil {
			t.Errorf("%s/%s: job continue-on-error %v", tc.file, tc.job, j.ContinueOnError)
		}
		var want any
		if tc.tolerated {
			want = true
		}
		n := 0
		for _, st := range j.Steps {
			if st.Run != tc.run {
				continue
			}
			n++
			if st.ContinueOnError != want || st.If != "" {
				t.Errorf("%s/%s: %q: continue-on-error %v (want %v), if %q", tc.file, tc.job, tc.run, st.ContinueOnError, want, st.If)
			}
		}
		if n != 1 {
			t.Errorf("%s/%s: %d steps run %q, want 1", tc.file, tc.job, n, tc.run)
		}
	}
}
