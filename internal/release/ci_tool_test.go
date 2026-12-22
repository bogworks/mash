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
// `go` whose `version -m` reports that version, so the test needs neither the runners' tools nor the network.
func runCITool(t *testing.T, version string, args ...string) (string, int) {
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
	write(filepath.Join(fake, "go"), `printf '%s: go1.27.2\n\tpath\texample.com/m/cmd/staticcheck\n\tmod\texample.com/m\t`+version+`\th1:x=\n' "$3"`+"\n")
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

// No workflow fetches staticcheck or govulncheck, and conformance, which tolerates findings, still fails on a missing or
// wrong tool through a step without continue-on-error.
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
	const check = "scripts/ci-tool --check staticcheck honnef.co/go/tools@v0.8.2"
	found := false
	for _, st := range load(t, "ci.yml").Jobs["conformance"].Steps {
		if st.Run == check {
			found = true
			if st.ContinueOnError != nil || st.If != "" {
				t.Errorf("conformance: the check step must fail the job: continue-on-error %v, if %q", st.ContinueOnError, st.If)
			}
		}
	}
	if !found {
		t.Errorf("conformance has no step running %q", check)
	}
}
