// Command ci-test-parts is the go test step of .github/actions/go-test: go test -count=1 -race over the packages given,
// with the tests of one slow package run in several processes side by side (ADR 0275).
//
//	ci-test-parts -split <package> -parts <n> -timeout <d> [-tags <tags>] <packages>
//
// The packages other than the split one run in one go test command, beside the parts. The test binary of the split
// package is built once and run once per part, as go test runs it: in the package's directory, with the environment and
// the timeout given. Each part has a temporary folder of its own (TMPDIR).
//
// No list of tests is kept anywhere: the binary lists its tests (tests, examples and fuzz targets, whose seeds run as
// tests), and test number i goes to part i modulo n. That order is the order of the source files, so slow tests that
// stand together are spread over the parts, and a new test lands in one of them.
//
// Before anything runs, the binary is asked which tests each part's -test.run pattern selects, and the command fails
// unless every test is selected by exactly one part. It also fails when a part exits with an error, is still running
// after its timeout, or ends before each of its tests reported that it passed or was skipped, and when a listing does not
// end within the timeout. The parts run with -test.v=test2json, as under go test -json: it marks the lines the testing
// package prints, so a test that prints such a line itself does not count.
//
// Exit 0: everything passed. Exit 1: a failure. Exit 2: usage.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// grace is how long a part may go on after its -test.timeout, which should have ended it, and how long its output, or a
// listing's, may stay open after it exited (a process it left behind holds it). go test allows both too.
var grace = time.Minute

// assign divides the tests over n parts. It is a variable so that a test can put a wrong one in its place.
var assign = roundRobin

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ci-test-parts", flag.ContinueOnError)
	fs.SetOutput(stderr)
	split := fs.String("split", "", "the package whose tests run in parts")
	n := fs.Int("parts", 0, "the number of parts")
	timeout := fs.Duration("timeout", 0, "the timeout of one package, and of one part")
	tags := fs.String("tags", "", "build tags")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *split == "" || *n < 1 || *timeout <= 0 || fs.NArg() == 0 {
		fmt.Fprintln(stderr, "usage: ci-test-parts -split <package> -parts <n> -timeout <d> [-tags <tags>] <packages>")
		return 2
	}
	r := &runner{split: *split, n: *n, timeout: *timeout, tags: *tags, out: &lockedWriter{w: stdout}, err: &lockedWriter{w: stderr}}
	if err := r.run(fs.Args()); err != nil {
		fmt.Fprintln(r.err, "ci-test-parts:", err)
		return 1
	}
	return 0
}

type runner struct {
	split    string
	n        int
	timeout  time.Duration
	tags     string
	out, err io.Writer
}

func (r *runner) run(patterns []string) error {
	pkg, dir, rest, err := r.packages(patterns)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "ci-test-parts-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	bin := filepath.Join(tmp, "split.test")
	if err := r.goCmd("test", "-c", "-race", "-tags", r.tags, "-o", bin, pkg).Run(); err != nil {
		return fmt.Errorf("go test -c %s: %w", pkg, err)
	}
	parts, err := r.plan(bin, dir)
	if err != nil {
		return err
	}

	errs := make([]error, len(parts)+1)
	var wg sync.WaitGroup
	if len(rest) > 0 {
		wg.Go(func() {
			args := []string{"test", "-count=1", "-race", "-timeout", r.timeout.String(), "-tags", r.tags}
			if err := r.goCmd(append(args, rest...)...).Run(); err != nil {
				errs[len(parts)] = fmt.Errorf("go test of the other packages: %w", err)
			}
		})
	}
	for i, tests := range parts {
		wg.Go(func() {
			name := fmt.Sprintf("%s (part %d of %d, %d tests)", pkg, i+1, len(parts), len(tests))
			partTmp := filepath.Join(tmp, fmt.Sprint(i+1))
			if err := os.Mkdir(partTmp, 0o700); err != nil {
				errs[i] = err
				return
			}
			start := time.Now()
			out, err := runPart(bin, dir, partTmp, tests, r.timeout)
			took := time.Since(start).Seconds()
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", name, err)
				fmt.Fprintf(r.out, "%s\n%v\nFAIL\t%s\t%.3fs\n", progress.ReplaceAll(out, nil), err, name, took)
				return
			}
			fmt.Fprintf(r.out, "ok  \t%s\t%.3fs\n", name, took)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// packages expands patterns to the packages to test and takes the split one, which must be among them, out of the list.
func (r *runner) packages(patterns []string) (pkg, dir string, rest []string, err error) {
	one, err := r.goList("{{.ImportPath}}\t{{.Dir}}", r.split)
	if err != nil {
		return "", "", nil, err
	}
	if len(one) != 1 {
		return "", "", nil, fmt.Errorf("-split %s is %d packages, want 1", r.split, len(one))
	}
	pkg, dir, _ = strings.Cut(one[0], "\t")
	all, err := r.goList("{{.ImportPath}}", patterns...)
	if err != nil {
		return "", "", nil, err
	}
	if !slices.Contains(all, pkg) {
		return "", "", nil, fmt.Errorf("%s is not one of the packages %s", pkg, strings.Join(patterns, " "))
	}
	return pkg, dir, slices.DeleteFunc(all, func(p string) bool { return p == pkg }), nil
}

// goList lists packages as go test -race sees them: without -race, one built only under the race detector is left out.
func (r *runner) goList(format string, patterns ...string) ([]string, error) {
	cmd := r.goCmd(append([]string{"list", "-race", "-tags", r.tags, "-f", format}, patterns...)...)
	cmd.Stdout = nil
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s: %w", strings.Join(patterns, " "), err)
	}
	return lines(out), nil
}

func (r *runner) goCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("go", args...)
	cmd.Stdout, cmd.Stderr = r.out, r.err
	return cmd
}

// plan divides the tests of the binary over the parts and has the binary confirm the division.
func (r *runner) plan(bin, dir string) ([][]string, error) {
	list := func(pattern string) ([]string, error) {
		// -test.timeout does not cover a listing, which runs the package's init functions and TestMain.
		ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "-test.list", pattern)
		cmd.Dir, cmd.Stderr, cmd.WaitDelay = dir, r.err, grace
		out, err := cmd.Output()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("listing the tests of %s: killed, still running after %v: %w", r.split, r.timeout, errors.Join(ctx.Err(), err))
		}
		if err != nil {
			return nil, fmt.Errorf("listing the tests of %s: %w", r.split, err)
		}
		return lines(out), nil
	}
	all, err := list(".*")
	if err != nil {
		return nil, err
	}
	if len(all) < r.n {
		return nil, fmt.Errorf("%s has %d tests, too few for %d parts", r.split, len(all), r.n)
	}
	parts := assign(all, r.n)
	selected := make([][]string, len(parts))
	for i, tests := range parts {
		if selected[i], err = list(pattern(tests)); err != nil {
			return nil, err
		}
	}
	if err := checkParts(all, selected); err != nil {
		return nil, err
	}
	return parts, nil
}

// roundRobin gives test number i to part i modulo n.
func roundRobin(tests []string, n int) [][]string {
	parts := make([][]string, n)
	for i, t := range tests {
		parts[i%n] = append(parts[i%n], t)
	}
	return parts
}

// pattern is the -test.run (and -test.list) pattern that selects exactly tests.
func pattern(tests []string) string {
	quoted := make([]string, len(tests))
	for i, t := range tests {
		quoted[i] = regexp.QuoteMeta(t)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

// checkParts refuses parts that together are not exactly the tests in all, each once.
func checkParts(all []string, parts [][]string) error {
	count := map[string]int{}
	for _, p := range parts {
		for _, t := range p {
			count[t]++
		}
	}
	var errs []error
	for _, t := range all {
		if count[t] != 1 {
			errs = append(errs, fmt.Errorf("%s is in %d parts, want 1", t, count[t]))
		}
		delete(count, t)
	}
	for t := range count {
		errs = append(errs, fmt.Errorf("%s is in a part and not a test of the package", t))
	}
	return errors.Join(errs...)
}

// The testing package starts each line of its own with this byte under -test.v=test2json.
const mark = "\x16"

var (
	// result is a line that says a test passed or was skipped. It follows directly on what the test printed last.
	result = regexp.MustCompile(mark + `--- (?:PASS|SKIP): (\S+) \(`)
	// progress is a line that go test without -v leaves out: a test started, went on, passed or was skipped.
	progress = regexp.MustCompile(mark + `(?:=== |--- PASS: |--- SKIP: ).*\n|` + mark)
)

// missing is the tests that out has no result of. A benchmark is listed with the tests and does not run.
func missing(tests []string, out []byte) []string {
	done := map[string]bool{}
	for _, m := range result.FindAllSubmatch(out, -1) {
		done[string(m[1])] = true
	}
	return slices.DeleteFunc(slices.Clone(tests), func(t string) bool { return done[t] || strings.HasPrefix(t, "Benchmark") })
}

// runPart runs the tests, with the flags go test -json gives a test binary, and returns the output.
func runPart(bin, dir, tmp string, tests []string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout+grace)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-test.paniconexit0", "-test.v=test2json", "-test.count=1", "-test.timeout="+timeout.String(), "-test.run="+pattern(tests))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PWD="+dir, "TMPDIR="+tmp)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGQUIT) } // prints the goroutines, as go test does
	cmd.WaitDelay = grace
	out, err := cmd.CombinedOutput()
	switch {
	case ctx.Err() != nil:
		return out, fmt.Errorf("killed, still running %v after its timeout: %w", grace, errors.Join(ctx.Err(), err))
	case err != nil:
		return out, err
	}
	if m := missing(tests, out); len(m) > 0 {
		return out, fmt.Errorf("exited 0 without a result of %d of its %d tests, the first %s", len(m), len(tests), m[0])
	}
	if !bytes.HasSuffix(out, []byte(mark+"PASS\n")) {
		return out, errors.New("exited 0 without the PASS line at the end")
	}
	return out, nil
}

func lines(b []byte) []string {
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' })
}

// lockedWriter lets the parts and go test write to one stream.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
