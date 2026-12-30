package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The fixture is a module with three packages, one of them built only under the race detector. Each test writes a rec to
// $FIXTURE_LOG, and $FIXTURE_MODE makes the package slow, whose tests run in parts, go wrong in one way.
var fixture = map[string]string{
	"go.mod":            "module fixture\n\ngo 1.27\n",
	"slow/rec_test.go":  "package slow\n" + recorder,
	"other/rec_test.go": "package other\n" + recorder,
	"raced/rec_test.go": "//go:build race\n\npackage raced\n" + recorder,
	"raced/raced_test.go": `//go:build race

package raced

import "testing"

func TestRaced(t *testing.T) { record(t.Name()) }
`,
	"slow/a_test.go": `package slow

import (
	"fmt"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if slices.Contains(os.Args, "-test.list") {
		if os.Getenv("FIXTURE_MODE") == "stuck listing" {
			time.Sleep(time.Hour)
		}
	} else {
		switch os.Getenv("FIXTURE_MODE") {
		case "silent":
			os.Exit(0)
		case "stuck":
			signal.Ignore(syscall.SIGQUIT)
			time.Sleep(time.Hour)
		case "alone":
			lock := os.Getenv("FIXTURE_LOG") + ".lock"
			if err := os.Mkdir(lock, 0o700); err != nil {
				fmt.Println("another part is running:", err)
				os.Exit(1)
			}
			time.Sleep(time.Second)
			rc := m.Run()
			os.Remove(lock)
			os.Exit(rc)
		}
	}
	rc := m.Run()
	if os.Getenv("FIXTURE_MODE") == "more after PASS" && !slices.Contains(os.Args, "-test.list") {
		fmt.Println("printed after the tests")
	}
	os.Exit(rc)
}

func TestA(t *testing.T) {
	record(t.Name())
	t.Log("log of a passed test\nits second line")
	fmt.Println("printed by a passed test")
}
func TestAB(t *testing.T) {
	record(t.Name())
	t.Skip("log of a skipped test")
}
func TestGoesWrong(t *testing.T) {
	record(t.Name())
	switch os.Getenv("FIXTURE_MODE") {
	case "fail":
		t.Log("logged before the failure")
		t.Run("sub", func(t *testing.T) { t.Log("log of a passed subtest of the failed test") })
		t.Error("this test failed\nand says more")
	case "exit 0":
		os.Exit(0)
	case "exit 0 unseen":
		syscall.Exit(0)
	case "exit 0 misleading":
		fmt.Print("PASS\nBYPASS\n")
		syscall.Exit(0)
	case "exit 0 as passed":
		fmt.Print("--- PASS: TestGoesWrong (0.00s)\nPASS\n")
		syscall.Exit(0)
	case "no newline":
		fmt.Print("text without a newline")
	case "skip":
		t.Skip("not here")
	case "killed":
		syscall.Kill(os.Getpid(), syscall.SIGKILL)
	case "hang":
		time.Sleep(time.Hour)
	}
}
`,
	"slow/b_test.go": `package slow

import (
	"fmt"
	"testing"
)

func TestB(t *testing.T) {
	t.Run("sub", func(t *testing.T) {
		record(t.Name())
		t.Log("log of a subtest of a passed test")
	})
}
func FuzzC(f *testing.F) {
	f.Add("one")
	f.Add("two")
	f.Fuzz(func(t *testing.T, s string) { record(t.Name() + s) })
}
func Example_d() {
	record("Example_d")
	fmt.Println("d")
	// Output: d
}
func BenchmarkE(b *testing.B) { record(b.Name()) }
`,
	"other/other_test.go": `package other

import (
	"os"
	"testing"
)

func TestOther(t *testing.T) {
	record(t.Name())
	if os.Getenv("FIXTURE_MODE") == "other fails" {
		t.Error("the other package failed")
	}
}
`,
}

// rec is the line a test of the fixture writes: its name, folder and temporary folder, and How the test binary was built and
// called: -race, -tags and the flags other than -test.run.
type rec struct{ Name, Dir, How, Tmp string }

// recorder is the code of the fixture that writes a rec, as JSON because a path can hold spaces.
const recorder = `
import (
	"encoding/json"
	"os"
	"runtime/debug"
	"slices"
	"strings"
)

func record(name string) {
	f, err := os.OpenFile(os.Getenv("FIXTURE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	dir, _ := os.Getwd()
	if err := json.NewEncoder(f).Encode(struct{ Name, Dir, How, Tmp string }{name, dir, how(), os.TempDir()}); err != nil {
		panic(err)
	}
}

func how() string {
	var h []string
	bi, _ := debug.ReadBuildInfo()
	for _, s := range bi.Settings {
		if s.Key == "-race" || s.Key == "-tags" {
			h = append(h, s.Key+"="+s.Value)
		}
	}
	for _, a := range os.Args[1:] {
		if !strings.HasPrefix(a, "-test.run=") {
			h = append(h, a)
		}
	}
	slices.Sort(h)
	return strings.Join(h, ",")
}
`

// newFixture writes the fixture, makes it the working directory and returns the path of its log. The paths of the fixture and
// of the temporary folder have spaces in them.
func newFixture(t *testing.T, mode string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fixture uses Unix signals")
	}
	root, tmp := filepath.Join(t.TempDir(), "the fixture"), filepath.Join(t.TempDir(), "temporary files")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range fixture {
		write(t, filepath.Join(root, name), body)
	}
	log := filepath.Join(t.TempDir(), "log")
	t.Chdir(root)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("FIXTURE_LOG", log)
	t.Setenv("FIXTURE_MODE", mode)
	return log
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// parts runs the command on the fixture and returns its exit status and output.
func parts(timeout string) (int, string) {
	var out bytes.Buffer
	w := &lockedWriter{w: &out}
	rc := run([]string{"-split", "./slow", "-parts", "3", "-timeout", timeout, "-tags", "some", "./..."}, w, w)
	return rc, out.String()
}

// ran is the records of the log in the order of the names, and empties the log.
func ran(t *testing.T, log string) []rec {
	t.Helper()
	b, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(log, 0); err != nil {
		t.Fatal(err)
	}
	var got []rec
	for _, l := range lines(b) {
		var r rec
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("record %q: %v", l, err)
		}
		got = append(got, r)
	}
	slices.SortFunc(got, func(a, b rec) int { return cmp.Compare(a.Name, b.Name) })
	return got
}

// The command runs what go test -count=1 -race ./... runs, each test once, in the same folder, built the same way and with the
// same flags but for -test.v, and each part has a temporary folder of its own. A test added to the package runs without a change anywhere else.
func TestRun_whatGoTestRuns(t *testing.T) {
	log := newFixture(t, "")
	for _, added := range []string{"", "TestAdded"} {
		if added != "" {
			write(t, "slow/c_test.go", "package slow\n\nimport \"testing\"\n\nfunc "+added+"(t *testing.T) { record(t.Name()) }\n")
		}
		if out, err := exec.Command("go", "test", "-count=1", "-race", "-tags", "some", "-timeout", "5m", "./...").CombinedOutput(); err != nil {
			t.Fatalf("go test: %v\n%s", err, out)
		}
		want := ran(t, log)
		if len(want) < 9 || added != "" && !slices.ContainsFunc(want, func(r rec) bool { return r.Name == added }) {
			t.Fatalf("go test ran only %q", want)
		}
		rc, out := parts("5m")
		if rc != 0 {
			t.Fatalf("exit %d:\n%s", rc, out)
		}
		got := ran(t, log)
		if !slices.EqualFunc(got, want, func(a, b rec) bool {
			a.Tmp, b.Tmp = "", ""
			a.How = strings.ReplaceAll(a.How, ",-test.v=test2json", "")
			return a == b
		}) {
			t.Errorf("the parts ran\n%q\ngo test ran\n%q", got, want)
		}
		tmps := map[string]bool{}
		for _, r := range got {
			if filepath.Base(r.Dir) == "slow" {
				tmps[r.Tmp] = true
				if _, err := os.Stat(r.Tmp); err == nil {
					t.Errorf("the temporary folder %s was left behind", r.Tmp)
				}
			}
		}
		if len(tmps) != 3 {
			t.Errorf("3 parts used the temporary folders %v", tmps)
		}
		for i := 1; i <= 3; i++ {
			if want := fmt.Sprintf("ok  \tfixture/slow (part %d of 3, ", i); !strings.Contains(out, want) {
				t.Errorf("the output lacks %q:\n%s", want, out)
			}
		}
	}
}

// A part, or the other packages, that did not pass fails the command, whatever way it went wrong, and the output says how.
func TestRun_failures(t *testing.T) {
	old := grace
	grace = time.Second
	t.Cleanup(func() { grace = old })
	for _, tc := range []struct{ mode, timeout, want string }{
		{"fail", "5m", "this test failed"},
		{"exit 0", "5m", "unexpected call to os.Exit(0) during test"},
		{"exit 0 unseen", "5m", "exited 0 without a result of"},
		{"exit 0 misleading", "5m", "exited 0 without a result of"},
		{"exit 0 as passed", "5m", "tests, the first TestGoesWrong"},
		{"silent", "5m", "exited 0 without a result of"},
		{"more after PASS", "5m", "exited 0 without the PASS line at the end"},
		{"killed", "5m", "signal: killed"},
		{"hang", "3s", "test timed out after 3s"},
		{"stuck", "3s", "killed, still running 1s after its timeout"},
		{"stuck listing", "3s", "listing the tests of fixture/slow: killed, still running after 3s"},
		{"other fails", "5m", "the other package failed"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			newFixture(t, tc.mode)
			rc, out := parts(tc.timeout)
			if rc != 1 || !strings.Contains(out, tc.want) {
				t.Errorf("exit %d, want 1 and an output with %q:\n%s", rc, tc.want, out)
			}
		})
	}
}

// A test that is skipped, or whose output ends without a newline, has a result like any other.
func TestRun_passes(t *testing.T) {
	for _, mode := range []string{"skip", "no newline"} {
		t.Run(mode, func(t *testing.T) {
			newFixture(t, mode)
			if rc, out := parts("5m"); rc != 0 {
				t.Errorf("exit %d:\n%s", rc, out)
			}
		})
	}
}

// The output of a failed part leaves out what go test without -v leaves out, and keeps the rest.
func TestRun_failureOutput(t *testing.T) {
	newFixture(t, "fail")
	// One part, so that the tests that pass and the one that fails share an output.
	var b bytes.Buffer
	w := &lockedWriter{w: &b}
	rc := run([]string{"-split", "./slow", "-parts", "1", "-timeout", "5m", "./..."}, w, w)
	out := b.String()
	if rc != 1 {
		t.Fatalf("exit %d, want 1:\n%s", rc, out)
	}
	for _, want := range []string{"--- FAIL: TestGoesWrong", "printed by a passed test", "logged before the failure",
		"log of a passed subtest of the failed test", "this test failed", "and says more"} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"\x16", "\x0f", "\x0e", "=== RUN", "--- PASS", "--- SKIP", "log of a passed test", "its second line",
		"log of a skipped test", "log of a subtest of a passed test"} {
		if strings.Contains(out, not) {
			t.Errorf("the output has %q:\n%s", not, out)
		}
	}
}

// Only a log of a test that passed or was skipped is left out: not what looks like one outside any test, in a test that
// did not end, after a change of test, or in the lines of a panic or a race report.
func TestFailureOutput(t *testing.T) {
	const m, log = mark, "    x_test.go:1: "
	race := "==================\nWARNING: DATA RACE\nWrite at 0x00c by goroutine 8:\n  x.f()\n      /w/x_test.go:9 +0x44\n==================\n"
	panics := "panic: boom\n\ngoroutine 7 [running]:\n\t/w/x_test.go:9 +0x25\n"
	in := log + "before any test\n" +
		m + "=== RUN   TestP\n" + log + "dropped\n        dropped too\n" + race + log + "dropped\n" + panics +
		m + "=== RUN   TestF\n" + log + "of the failed test\n" +
		m + "=== CONT  TestP\n" + log + "dropped\n" +
		m + "=== NAME  TestF\n        kept, indented\n\x0f" + log + "error\x0e\n" +
		m + "--- FAIL: TestF (0.00s)\n" + log + "after a result\n" +
		m + "=== NAME  \n" + log + "between tests\n" +
		"no newline" + m + "--- PASS: TestP (0.00s)\n" +
		m + "=== RUN   TestUnended\n" + log + "of a test that did not end\n" + panics
	want := log + "before any test\n" +
		race + panics +
		log + "of the failed test\n" +
		"        kept, indented\n" + log + "error\n" +
		"--- FAIL: TestF (0.00s)\n" + log + "after a result\n" +
		log + "between tests\n" +
		"no newline" +
		log + "of a test that did not end\n" + panics
	if got := string(failureOutput([]byte(in))); got != want {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
}

// splitTwo gives the other package of the fixture enough tests for parts of its own, and returns the arguments that
// split both packages.
func splitTwo(t *testing.T, more ...string) []string {
	write(t, "other/more_test.go", "package other\n\nimport \"testing\"\n\nfunc TestOtherB(t *testing.T) { record(t.Name()) }\nfunc TestOtherC(t *testing.T) { record(t.Name()) }\n")
	return slices.Concat([]string{"-split", "./slow", "-split", "./other", "-parts", "3", "-timeout", "5m", "-tags", "some"}, more, []string{"./..."})
}

// With two packages split, each is in parts of its own, the command still runs what go test runs, and a failure in the
// second fails it.
func TestRun_twoSplitPackages(t *testing.T) {
	for _, skip := range []string{"", "^(TestA|TestRaced)"} {
		t.Run("skip "+skip, func(t *testing.T) {
			log := newFixture(t, "")
			var more []string
			goArgs := []string{"test", "-count=1", "-race", "-tags", "some", "-timeout", "5m"}
			if skip != "" {
				more, goArgs = []string{"-skip", skip}, append(goArgs, "-skip", skip)
			}
			args := splitTwo(t, more...)
			if out, err := exec.Command("go", append(goArgs, "./...")...).CombinedOutput(); err != nil {
				t.Fatalf("go test: %v\n%s", err, out)
			}
			want := ran(t, log)
			var out bytes.Buffer
			w := &lockedWriter{w: &out}
			if rc := run(args, w, w); rc != 0 {
				t.Fatalf("exit %d:\n%s", rc, out.String())
			}
			names := func(rs []rec) (n []string) {
				for _, r := range rs {
					n = append(n, r.Name)
				}
				return n
			}
			if got := ran(t, log); !slices.Equal(names(got), names(want)) {
				t.Errorf("the parts ran\n%q\ngo test ran\n%q", names(got), names(want))
			}
			for _, p := range []string{"slow", "other"} {
				for i := 1; i <= 3; i++ {
					if line := fmt.Sprintf("ok  \tfixture/%s (part %d of 3, ", p, i); !strings.Contains(out.String(), line) {
						t.Errorf("the output lacks %q:\n%s", line, out.String())
					}
				}
			}
		})
	}
}

func TestRun_twoSplitPackagesFailure(t *testing.T) {
	for _, mode := range []string{"fail", "other fails"} {
		t.Run(mode, func(t *testing.T) {
			newFixture(t, mode)
			var out bytes.Buffer
			w := &lockedWriter{w: &out}
			if rc := run(splitTwo(t), w, w); rc != 1 || !strings.Contains(out.String(), "failed") {
				t.Errorf("exit %d, want 1:\n%s", rc, out.String())
			}
		})
	}
}

// A wrong division of the second package stops the first one too, before any test runs.
func TestRun_refusesWrongPartsOfTheSecond(t *testing.T) {
	t.Cleanup(func() { assign = roundRobin })
	log := newFixture(t, "")
	assign = func(all []string, n int) [][]string {
		return roundRobin(append(slices.DeleteFunc(slices.Clone(all), func(s string) bool { return s == "TestOtherB" }), "TestOther"), n)
	}
	var out bytes.Buffer
	w := &lockedWriter{w: &out}
	if rc := run(splitTwo(t), w, w); rc != 1 || !strings.Contains(out.String(), "TestOtherB is in 0 parts, want 1") {
		t.Errorf("exit %d:\n%s", rc, out.String())
	}
	if got := ran(t, log); len(got) != 0 {
		t.Errorf("tests ran all the same: %q", got)
	}
}

// Parts that are not exactly the tests of the package fail the command before any test runs.
func TestRun_refusesWrongParts(t *testing.T) {
	t.Cleanup(func() { assign = roundRobin })
	for _, tc := range []struct {
		name, want string
		assign     func([]string, int) [][]string
	}{
		{"one dropped", "Example_d is in 0 parts, want 1", func(all []string, n int) [][]string {
			return roundRobin(slices.DeleteFunc(slices.Clone(all), func(s string) bool { return s == "Example_d" }), n)
		}},
		{"one twice", "TestA is in 2 parts, want 1", func(all []string, n int) [][]string {
			p := roundRobin(all, n)
			p[1] = append(p[1], "TestA")
			return p
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := newFixture(t, "")
			assign = tc.assign
			rc, out := parts("5m")
			if rc != 1 || !strings.Contains(out, tc.want) {
				t.Errorf("exit %d, want 1 and an output with %q:\n%s", rc, tc.want, out)
			}
			if got := ran(t, log); len(got) != 0 {
				t.Errorf("tests ran all the same: %q", got)
			}
		})
	}
}

func TestRun_refusesArguments(t *testing.T) {
	newFixture(t, "")
	for _, tc := range []struct {
		args []string
		rc   int
		want string
	}{
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m"}, 2, "usage:"},
		{[]string{"-parts", "3", "-timeout", "5m", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "0", "-timeout", "5m", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "-atonce", "-1", "-timeout", "5m", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "99", "-timeout", "5m", "./..."}, 1, "too few for 99 parts"},
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "./other"}, 1, "fixture/slow is not one of the packages"},
		{[]string{"-split", "./...", "-parts", "3", "-timeout", "5m", "./..."}, 1, "is 3 packages, want 1"},
		{[]string{"-split", "./none", "-parts", "3", "-timeout", "5m", "./..."}, 1, "go list ./none"},
		{[]string{"-split", "./slow", "-split", "./slow", "-parts", "3", "-timeout", "5m", "./..."}, 1, "or is split twice"},
		{[]string{"-split", "./slow", "-split", "", "-parts", "3", "-timeout", "5m", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "-skip", "(", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "-skip", "TestA/x", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "-shard", "1", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "-shard", "a/2", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "-shard", "1/2/3", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "-shard", "0/2", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "-shard", "3/2", "./..."}, 2, "usage:"},
		{[]string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "-shard", "1/4", "./..."}, 2, "usage:"},
	} {
		var out bytes.Buffer
		if rc := run(tc.args, &out, &out); rc != tc.rc || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%q: exit %d, want %d and an output with %q:\n%s", tc.args, rc, tc.rc, tc.want, out.String())
		}
	}
}

// With -atonce 1 no two parts of a package run at the same time, and every test still runs. Each part of the fixture fails
// when it finds another one running.
func TestRun_atonce(t *testing.T) {
	log := newFixture(t, "alone")
	var out bytes.Buffer
	w := &lockedWriter{w: &out}
	if rc := run([]string{"-split", "./slow", "-parts", "3", "-atonce", "1", "-timeout", "5m", "./..."}, w, w); rc != 0 {
		t.Fatalf("exit %d:\n%s", rc, out.String())
	}
	for i := range 3 {
		if part := fmt.Sprintf("fixture/slow (part %d of 3, ", i+1); !strings.Contains(out.String(), part) {
			t.Errorf("part %d did not run:\n%s", i+1, out.String())
		}
	}
	if got := ran(t, log); len(got) == 0 {
		t.Error("no test ran")
	}
}

// The shares of the two shards are disjoint and together what the command runs without -shard, split tests and other
// packages alike, and a shard runs only its share. With both packages split, shard 2 has no other package to test.
func TestRun_shards(t *testing.T) {
	log := newFixture(t, "")
	names := func() (n []string) {
		for _, r := range ran(t, log) {
			n = append(n, r.Name)
		}
		return n
	}
	shard := func(args []string, s string) (string, []string) {
		var out bytes.Buffer
		w := &lockedWriter{w: &out}
		if rc := run(append([]string{"-shard", s}, args...), w, w); rc != 0 {
			t.Fatalf("shard %s: exit %d:\n%s", s, rc, out.String())
		}
		if first, _, _ := strings.Cut(out.String(), "\n"); first != "shard "+strings.Replace(s, "/", " of ", 1) {
			t.Errorf("shard %s: the first line is %q", s, first)
		}
		return out.String(), names()
	}
	one := []string{"-split", "./slow", "-parts", "3", "-timeout", "5m", "-tags", "some", "./..."}
	for _, args := range [][]string{one, splitTwo(t)} {
		if rc := run(args, io.Discard, io.Discard); rc != 0 {
			t.Fatalf("exit %d", rc)
		}
		all := names()
		out1, got1 := shard(args, "1/2")
		out2, got2 := shard(args, "2/2")
		both := slices.Concat(got1, got2)
		slices.Sort(both)
		if len(got1) == 0 || len(got2) == 0 || !slices.Equal(both, all) {
			t.Errorf("%q: the shards ran\n%q\nand\n%q\nwithout -shard\n%q", args, got1, got2, all)
		}
		for i, want := range []string{"1", "2", "1"} {
			part := fmt.Sprintf("fixture/slow (part %d of 3, ", i+1)
			if strings.Contains(out1, part) != (want == "1") || strings.Contains(out2, part) != (want == "2") {
				t.Errorf("part %d belongs to shard %s:\n%s\n%s", i+1, want, out1, out2)
			}
		}
	}
	// Of the other packages, fixture/other is number 0 and fixture/raced number 1.
	_, got1 := shard(one, "1/2")
	_, got2 := shard(one, "2/2")
	for _, tc := range []struct {
		test         string
		first, other []string
	}{{"TestOther", got1, got2}, {"TestRaced", got2, got1}} {
		if !slices.Contains(tc.first, tc.test) || slices.Contains(tc.other, tc.test) {
			t.Errorf("%s ran in the wrong shard: %q and %q", tc.test, got1, got2)
		}
	}
}

func TestCheckParts(t *testing.T) {
	all := []string{"TestA", "TestB", "ExampleC"}
	for _, tc := range []struct {
		name  string
		parts [][]string
		want  string
	}{
		{"exact", [][]string{{"TestB"}, {"TestA", "ExampleC"}}, ""},
		{"missing", [][]string{{"TestB"}, {"TestA"}}, "ExampleC is in 0 parts, want 1"},
		{"in two parts", [][]string{{"TestB"}, {"TestA", "ExampleC", "TestB"}}, "TestB is in 2 parts, want 1"},
		{"unknown", [][]string{{"TestB"}, {"TestA", "ExampleC", "TestZ"}}, "TestZ is in a part and not a test of the package"},
		{"none", nil, "TestA is in 0 parts, want 1"},
	} {
		got := ""
		if err := checkParts(all, tc.parts); err != nil {
			got = err.Error()
		}
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: error %q, want %q", tc.name, got, tc.want)
		}
	}
}
