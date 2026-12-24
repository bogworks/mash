//go:build !e2e

package policye2e

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The 450-endpoint run takes longer than the usual go test timeout, on both ways run.sh starts the tests.
func TestRunShGivesThe450RunLonger(t *testing.T) {
	for _, built := range []bool{true, false} {
		for _, big := range []string{"", "1"} {
			dir := t.TempDir()
			bin, path := filepath.Join(dir, "bin"), filepath.Join(dir, "path")
			for _, d := range []string{bin, path} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			write := func(file, script string) {
				if err := os.WriteFile(file, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// run.sh digests every file the run executes, so each must be there
			for _, n := range []string{"mash", "mashctl", "mashctl-policy", "nats-server", "nats", "policymigrate"} {
				write(filepath.Join(bin, n), "#!/bin/sh\n")
			}
			const testBin = "#!/bin/sh\necho \"ARGS $*\"\n"
			if built {
				write(filepath.Join(bin, "policye2e.test"), testBin)
			} else {
				// go test -c -o PATH: the stub writes the test binary to PATH
				write(filepath.Join(path, "go"), `#!/bin/sh
[ "$1 $2" = "test -c" ] || exit 1
while [ $# -gt 0 ] && [ "$1" != -o ]; do shift; done
[ -n "$2" ] || exit 1
cat >"$2" <<'EOF'
`+testBin+`EOF
chmod 700 "$2"
`)
			}
			cmd := exec.Command("bash", "run.sh", "run")
			cmd.Env = []string{"PATH=" + path + ":" + os.Getenv("PATH"), "HOME=" + dir, "E2E_WORK=" + filepath.Join(dir, "work"),
				"E2E_BIN=" + bin, "E2E_COMMIT=x", "E2E_CREATE_450=" + big}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run.sh: %v\n%s", err, out)
			}
			want := "timeout 75m"
			if big == "1" {
				want = "timeout 4h"
			}
			if !strings.Contains(string(out), want) {
				t.Errorf("built %v, E2E_CREATE_450=%q: want %q in\n%s", built, big, want, out)
			}
		}
	}
}

// runShBinaries are the files run.sh digests, besides the test binary.
var runShBinaries = []string{"mash", "mashctl", "mashctl-policy", "nats-server", "nats", "policymigrate"}

// goStub is a go that builds every file it is asked for: a stub, or TEST_BIN for the test binary.
const goStub = `#!/bin/sh
echo "go $*" >>"$GO_LOG"
if [ "$1" = install ]; then out=$GOBIN/nats; fi
while [ $# -gt 0 ]; do if [ "$1" = -o ]; then out=$2; fi; shift; done
case $out in *.test) cp "$TEST_BIN" "$out" ;; *) echo "#!/bin/sh" >"$out" ;; esac
chmod 700 "$out"
`

func writeFile(t *testing.T, file, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(data), 0o700); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// runScript runs a script of this folder from a copy in dir/tree, so that nothing it does reaches this repository, with
// dir as the working directory and dir/path first on PATH. It returns the output and the exit code.
func runScript(t *testing.T, dir, script, arg string, env ...string) (string, int) {
	t.Helper()
	file := filepath.Join(dir, "tree/scripts/policye2e", script)
	writeFile(t, file, readFile(t, script))
	cmd := exec.Command("bash", file, arg)
	cmd.Dir = dir
	// PWD: without it bash names dir by its physical path, which is another one where the temporary folder is a symlink (macOS)
	cmd.Env = append([]string{"PWD=" + dir, "PATH=" + filepath.Join(dir, "path") + ":" + os.Getenv("PATH"), "HOME=" + dir, "E2E_COMMIT=x",
		"GO_LOG=" + filepath.Join(dir, "go.log"), "TEST_BIN=" + filepath.Join(dir, "test-bin")}, env...)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("%s: %v", script, err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

// runShDir makes a folder with the binaries (the test binary is the shell script testBin) in bin and goStub in path.
func runShDir(t *testing.T, testBin string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range runShBinaries {
		writeFile(t, filepath.Join(dir, "bin", n), "#!/bin/sh\n# "+n+"\n")
	}
	writeFile(t, filepath.Join(dir, "bin/policye2e.test"), testBin)
	writeFile(t, filepath.Join(dir, "test-bin"), testBin)
	writeFile(t, filepath.Join(dir, "path/go"), goStub)
	return dir
}

// field is the rest of the first line of out that starts with name and a space.
func field(out, name string) string {
	for _, l := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(l, name+" "); ok {
			return v
		}
	}
	return ""
}

// A rebuild in E2E_BIN while the tests run changes neither the files they execute nor what the receipt says of them.
func TestRunShRunsAndDigestsCopies(t *testing.T) {
	dir := runShDir(t, `#!/bin/sh
echo "SELF $0"
echo "BIN $E2E_BIN"
for f in "$HOME"/bin/*; do echo rebuilt >"$f.new"; chmod 700 "$f.new"; mv "$f.new" "$f"; done
`)
	out, rc := runScript(t, dir, "run.sh", "run", "E2E_BIN="+dir+"/bin", "E2E_WORK="+dir+"/work")
	if rc != 0 {
		t.Fatalf("exit %d\n%s", rc, out)
	}
	bin, receipt := field(out, "BIN"), readFile(t, dir+"/work/receipt.md")
	if self := field(out, "SELF"); self != bin+"/policye2e.test" {
		t.Errorf("the test binary run is %s, the binaries are in %s", self, bin)
	}
	for _, n := range append([]string{"policye2e.test"}, runShBinaries...) {
		want := fmt.Sprintf("binary sha256: %x  %s\n", sha256.Sum256([]byte(readFile(t, filepath.Join(bin, n)))), n)
		if !strings.Contains(receipt, want) {
			t.Errorf("the receipt does not name the %s the tests had: want %q in\n%s", n, want, receipt)
		}
	}
}

// A run that stops before its tests leaves an earlier receipt as it was, and no empty one.
func TestRunShStoppedRunLeavesTheReceipt(t *testing.T) {
	for name, spoil := range map[string]func(dir string) error{
		"the test binary does not compile": func(dir string) error {
			return errors.Join(os.Remove(dir+"/bin/policye2e.test"), os.WriteFile(dir+"/path/go", []byte("#!/bin/sh\nexit 1\n"), 0o700))
		},
		"a binary is missing":        func(dir string) error { return os.Remove(dir + "/bin/nats") },
		"a binary is not executable": func(dir string) error { return os.Chmod(dir+"/bin/nats", 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := runShDir(t, "#!/bin/sh\necho STARTED\n")
			if err := spoil(dir); err != nil {
				t.Fatal(err)
			}
			writeFile(t, dir+"/earlier.md", "earlier\n")
			for i, receipt := range []string{dir + "/earlier.md", dir + "/none.md"} {
				out, rc := runScript(t, dir, "run.sh", "run", "E2E_BIN="+dir+"/bin", fmt.Sprintf("E2E_WORK=%s/work%d", dir, i), "E2E_RECEIPT="+receipt)
				if rc == 0 || strings.Contains(out, "STARTED") {
					t.Fatalf("exit %d: want a run that stops before its tests\n%s", rc, out)
				}
			}
			if got := readFile(t, dir+"/earlier.md"); got != "earlier\n" {
				t.Errorf("the earlier receipt is now %q", got)
			}
			if _, err := os.Stat(dir + "/none.md"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a receipt was left (stat: %v)", err)
			}
		})
	}
}

// run.sh all takes relative paths from the folder it is started in, before and after the build.
func TestRunShAllWithRelativePaths(t *testing.T) {
	for _, work := range []string{"work", "./work", "$PWD/work"} {
		dir := runShDir(t, "#!/bin/sh\necho \"OLD $(cat \"$E2E_OLD_BIN/mash\")\"\necho \"SETUP $E2E_SETUP_SCRIPT\"\necho \"ENDPOINT $E2E_ENDPOINT_DIR\"\n")
		writeFile(t, dir+"/old/mash", "released mash")
		writeFile(t, dir+"/old/mashctl", "released mashctl")
		out, rc := runScript(t, dir, "run.sh", "all", "E2E_WORK="+strings.Replace(work, "$PWD", dir, 1), "E2E_BIN=work/tools",
			"E2E_RECEIPT=receipt.md", "E2E_OLD_BIN=old", "E2E_SETUP_SCRIPT=setup.sh", "E2E_ENDPOINT_DIR=endpoint")
		if rc != 0 {
			t.Errorf("E2E_WORK=%s: exit %d\n%s", work, rc, out)
			continue
		}
		if old, setup := field(out, "OLD"), field(out, "SETUP"); old != "released mash" || setup != dir+"/setup.sh" {
			t.Errorf("E2E_WORK=%s: the tests got the old mash %q and E2E_SETUP_SCRIPT=%s", work, old, setup)
		}
		if got := field(out, "ENDPOINT"); got != dir+"/endpoint" {
			t.Errorf("E2E_WORK=%s: the tests got E2E_ENDPOINT_DIR=%s", work, got)
		}
		for _, f := range []string{"work/tools/mash", "work/test.log", "receipt.md"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
				t.Errorf("E2E_WORK=%s: %v", work, err)
			}
		}
	}
}

// The upgrade test gets copies of the released mash and mashctl alone: a nats-server or nats beside them would come before
// the recorded ones on its PATH. ./ is the folder run.sh is started in. A run that cannot copy them stops before its tests.
func TestRunShOldBinHoldsOnlyTheReleasedBinaries(t *testing.T) {
	for _, c := range []struct {
		mode, old, want string
		rc              int
	}{
		{mode: "run", old: "old", want: "mash mashctl"},
		{mode: "run", old: "$PWD/old", want: "mash mashctl"},
		{mode: "run", old: "./", want: "mash mashctl"},
		{mode: "run", old: ".//old", want: "mash mashctl"},
		{mode: "all", old: "./", want: "mash mashctl"}, // the build changes folder
		{mode: "run", old: ""},
		{mode: "run", old: "part", rc: 1},
	} {
		t.Run(c.mode+" E2E_OLD_BIN="+c.old, func(t *testing.T) {
			dir := runShDir(t, "#!/bin/sh\necho STARTED\n[ -z \"$E2E_OLD_BIN\" ] || echo OLD $(ls \"$E2E_OLD_BIN\")\n")
			for _, f := range []string{"mash", "mashctl", "nats-server", "nats"} {
				writeFile(t, filepath.Join(dir, "old", f), "#!/bin/sh\n")
				writeFile(t, filepath.Join(dir, f), "#!/bin/sh\n")
			}
			writeFile(t, dir+"/part/mash", "#!/bin/sh\n")
			bin := map[string]string{"run": "bin", "all": "built"}[c.mode]
			out, rc := runScript(t, dir, "run.sh", c.mode, "E2E_BIN="+bin, "E2E_WORK=work", "E2E_OLD_BIN="+strings.Replace(c.old, "$PWD", dir, 1))
			if started := strings.Contains(out, "STARTED\n"); rc != c.rc || started != (c.rc == 0) {
				t.Fatalf("exit %d, want %d; tests started: %v\n%s", rc, c.rc, started, out)
			}
			if got := field(out, "OLD"); got != c.want {
				t.Errorf("the folder of the upgrade test holds %q, want %q\n%s", got, c.want, out)
			}
		})
	}
}

// The script container.sh runs in the container gives run.sh copies of the two released binaries, which the container's user
// can read. It runs here with stubs for what needs root.
func TestContainerShInnerCopiesTheOldBin(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"mash", "mashctl"} {
		writeFile(t, filepath.Join(dir, "old", f), "released "+f)
	}
	writeFile(t, dir+"/path/podman", "#!/bin/sh\n")
	writeFile(t, dir+"/path/timeout", "#!/bin/sh\nshift\nexec \"$@\"\n") // macOS has none
	if out, rc := runScript(t, dir, "container.sh", "scratch", "E2E_OLD_BIN=old"); rc != 0 {
		t.Fatalf("container.sh: exit %d\n%s", rc, out)
	}
	for _, f := range []string{"apt-get", "useradd"} {
		writeFile(t, filepath.Join(dir, "path", f), "#!/bin/sh\n")
	}
	writeFile(t, dir+"/path/chown", "#!/bin/sh\necho \"CHOWN $*\"\n")
	writeFile(t, dir+"/path/su", "#!/bin/sh\necho \"OLD $E2E_OLD_BIN\"\ncat \"$E2E_OLD_BIN/mash\" \"$E2E_OLD_BIN/mashctl\"\n")
	writeFile(t, dir+"/src/file", "")
	cmd := exec.Command("bash", dir+"/scratch/ctl/inner.sh")
	cmd.Env = []string{"PATH=" + dir + "/path:" + os.Getenv("PATH"), "TMPDIR=" + dir, "SRC_RO=" + dir + "/src", "WORK=" + dir + "/work", "E2E_OLD_BIN=" + dir + "/old"}
	b, err := cmd.CombinedOutput()
	out := string(b)
	if err != nil {
		t.Fatalf("inner.sh: %v\n%s", err, out)
	}
	old := field(out, "OLD")
	if old == "" || old == dir+"/old" || !strings.Contains(out, "CHOWN -R t "+old+"\n") || !strings.Contains(out, "released mashreleased mashctl") {
		t.Errorf("run.sh got E2E_OLD_BIN=%s, want a new folder with both binaries that belongs to t\n%s", old, out)
	}
}

// With an endpoint host, E2E_ENDPOINT_DIR is a path there, so run.sh hands it on as it is.
func TestRunShKeepsTheEndpointDirOfAnotherHost(t *testing.T) {
	dir := runShDir(t, "#!/bin/sh\necho \"ENDPOINT $E2E_ENDPOINT_DIR\"\n")
	out, rc := runScript(t, dir, "run.sh", "run", "E2E_BIN=bin", "E2E_WORK=work", "E2E_ENDPOINT_SSH=bob@example.invalid", "E2E_ENDPOINT_DIR=endpoint")
	if got := field(out, "ENDPOINT"); rc != 0 || got != "endpoint" {
		t.Errorf("exit %d, E2E_ENDPOINT_DIR=%s\n%s", rc, got, out)
	}
}

// Without sha256sum (exit 127 is the shell's "not found") the digests come from shasum -a 256.
func TestRunShDigestsWithShasum(t *testing.T) {
	dir := runShDir(t, "#!/bin/sh\n")
	sum := strings.Repeat("ab", 32)
	writeFile(t, dir+"/path/sha256sum", "#!/bin/sh\nexit 127\n")
	writeFile(t, dir+"/path/shasum", "#!/bin/sh\n[ \"$*\" = \"-a 256\" ] && echo \""+sum+"  -\"\n")
	out, rc := runScript(t, dir, "run.sh", "run", "E2E_BIN="+dir+"/bin", "E2E_WORK="+dir+"/work")
	if rc != 0 {
		t.Fatalf("exit %d\n%s", rc, out)
	}
	if receipt := readFile(t, dir+"/work/receipt.md"); !strings.Contains(receipt, "binary sha256: "+sum+"  mash\n") {
		t.Errorf("no shasum digest in the receipt:\n%s", receipt)
	}
}

// The check that a subtest ran cannot judge a filter with both '|' and '/', so such a filter is refused before anything
// is built or emptied; either of them alone is accepted.
func TestRunShRefusesAlternativesWithSubtests(t *testing.T) {
	const testBin = "#!/bin/sh\necho '=== RUN   TestA/x'\necho 'PASS: TestA' >>\"$E2E_RECEIPT\"\n"
	for filter, refused := range map[string]bool{"TestA/x|TestB/y": true, "TestA|TestB/nomatch": true, "TestA/x": false, "TestA|TestB": false} {
		for _, mode := range []string{"run", "all"} {
			dir := runShDir(t, testBin)
			writeFile(t, dir+"/receipt.md", "earlier\n")
			bin := dir + "/bin"
			if mode == "all" {
				bin = dir + "/new"
			}
			out, rc := runScript(t, dir, "run.sh", mode, "E2E_BIN="+bin, "E2E_WORK="+dir+"/work", "E2E_RECEIPT="+dir+"/receipt.md", "E2E_RUN="+filter)
			if !refused {
				if rc != 0 {
					t.Errorf("%s with E2E_RUN=%s: exit %d\n%s", mode, filter, rc, out)
				}
				continue
			}
			if rc != 2 || !strings.Contains(out, "has both '|' and '/'") {
				t.Errorf("%s with E2E_RUN=%s: exit %d, want 2 and the reason\n%s", mode, filter, rc, out)
			}
			if got := readFile(t, dir+"/receipt.md"); got != "earlier\n" {
				t.Errorf("%s with E2E_RUN=%s: the receipt is now %q", mode, filter, got)
			}
			if _, err := os.Stat(dir + "/go.log"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s with E2E_RUN=%s: go was called (stat: %v)", mode, filter, err)
			}
		}
	}
}

// container.sh hands the released binaries of the upgrade test to the container, read-only. A full run without them stops
// before the container starts; a filtered run does not need them.
func TestContainerShOldBin(t *testing.T) {
	for _, c := range []struct {
		name, old, filter string
		rc                int
		mounted           bool
		reason            string // of a refusal; empty is the one of a full run
	}{
		{name: "full, given", old: "old", mounted: true},
		{name: "full, not given", rc: 2},
		{name: "full, without mashctl", old: "part", rc: 2},
		{name: "filtered, given", old: "old", filter: "TestA", mounted: true},
		{name: "filtered, no such folder", old: "none", filter: "TestA", rc: 2, reason: "E2E_OLD_BIN=none is not a folder"},
		{name: "filtered, not given", filter: "TestA"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range []string{"old/mash", "old/mashctl", "part/mash"} {
				writeFile(t, filepath.Join(dir, f), "#!/bin/sh\n")
			}
			writeFile(t, dir+"/path/podman", "#!/bin/sh\nif [ \"$1\" = run ]; then printf '%s\\n' \"$@\" >\"$HOME/podman.args\"; fi\n")
			writeFile(t, dir+"/path/timeout", "#!/bin/sh\nshift\nexec \"$@\"\n") // macOS has none
			// a relative folder, as a caller may give it
			out, rc := runScript(t, dir, "container.sh", "scratch", "E2E_OLD_BIN="+c.old, "E2E_RUN="+c.filter)
			if rc != c.rc {
				t.Fatalf("exit %d, want %d\n%s", rc, c.rc, out)
			}
			if c.rc != 0 {
				if c.reason == "" {
					c.reason = "a full run needs E2E_OLD_BIN"
				}
				if !strings.Contains(out, c.reason) {
					t.Errorf("the reason is not given:\n%s", out)
				}
				if _, err := os.Stat(dir + "/podman.args"); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("podman run was called (stat: %v)", err)
				}
				return
			}
			args := readFile(t, dir+"/podman.args")
			if got := strings.Contains(args, "\n-v\n"+dir+"/old:/old-bin:ro\n") && strings.Contains(args, "\nE2E_OLD_BIN=/old-bin\n"); got != c.mounted {
				t.Errorf("E2E_OLD_BIN handed over: %v, want %v\n%s", got, c.mounted, args)
			}
		})
	}
}
