// Command ci-test-parts is the go test step of .github/actions/go-test: go test -count=1 -race over the packages given,
// with the tests of each slow package named by -split run in several processes side by side (ADR 0275, ADR 0285).
//
//	ci-test-parts -split <package>... -parts <n> -timeout <d> [-atonce <n>] [-tags <tags>] [-skip <pattern>] [-shard <i>/<n>] <packages>
//
// The packages other than the split ones run in one go test command, beside the parts. The test binary of each split
// package is built once and run once per part, as go test runs it: in the package's directory, with the environment and
// the timeout given. Each part has a temporary folder of its own (TMPDIR). -skip leaves out what go test -skip leaves
// out, for a pattern without a slash.
//
// -atonce n runs at most n parts of a package at the same time; the next starts when one ends, and its timeout starts then.
// More parts than that make each part shorter without more processes side by side.
//
// No list of tests is kept anywhere: the binary lists its tests (tests, examples and fuzz targets, whose seeds run as
// tests), and test number i goes to part i modulo n. That order is the order of the source files, so slow tests that
// stand together are spread over the parts, and a new test lands in one of them.
//
// Before anything runs, each binary is asked which tests each part's -test.run pattern selects, and the command fails
// unless every test of its package that -skip leaves in is selected by exactly one part. It also fails when a part exits
// with an error, is still running
// after its timeout, or ends before each of its tests reported that it passed or was skipped, and when a listing does not
// end within the timeout. The parts run with -test.v=test2json, as under go test -json: it marks the lines the testing
// package prints, so a test that prints such a line itself does not count.
//
// -shard i/n runs one of n shares of the work, so that n jobs can do it side by side: part p of each split package (from 0)
// belongs to shard p mod n (+1), and so does package k of the others, in go list order. Every shard builds the split
// packages and checks the whole division.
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
	"strconv"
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
	var split []string
	fs.Func("split", "a package whose tests run in parts; may be given more than once", func(s string) error {
		split = append(split, s)
		return nil
	})
	n := fs.Int("parts", 0, "the number of parts of each split package")
	timeout := fs.Duration("timeout", 0, "the timeout of one package, and of one part")
	atonce := fs.Int("atonce", 0, "run at most this many parts of a package at the same time; 0 is all of them")
	tags := fs.String("tags", "", "build tags")
	skip := fs.String("skip", "", "leave out the tests this pattern matches, as go test -skip does; no slash")
	shard := fs.String("shard", "", "i/n: run share i of n of the parts and of the other packages")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	i, of, shardOK := parseShard(*shard)
	skipped, err := regexp.Compile(*skip)
	if len(split) == 0 || slices.Contains(split, "") || *n < 1 || *atonce < 0 || *timeout <= 0 || fs.NArg() == 0 || err != nil || strings.Contains(*skip, "/") || !shardOK || of > *n {
		fmt.Fprintln(stderr, "usage: ci-test-parts -split <package>... -parts <n> -timeout <d> [-atonce <n>] [-tags <tags>] [-skip <pattern>] [-shard <i>/<n>] <packages>")
		return 2
	}
	r := &runner{n: *n, shard: i, shards: of, timeout: *timeout, tags: *tags, out: &lockedWriter{w: stdout}, err: &lockedWriter{w: stderr}}
	if r.atonce = *atonce; r.atonce == 0 {
		r.atonce = *n
	}
	if *shard != "" {
		fmt.Fprintf(r.out, "shard %d of %d\n", i, of)
	}
	if *skip != "" {
		r.skip = skipped
	}
	if err := r.run(split, fs.Args()); err != nil {
		fmt.Fprintln(r.err, "ci-test-parts:", err)
		return 1
	}
	return 0
}

// parseShard reads -shard. Empty is the one shard of one, which is everything.
func parseShard(s string) (i, n int, ok bool) {
	if s == "" {
		return 1, 1, true
	}
	a, b, _ := strings.Cut(s, "/")
	i, erri := strconv.Atoi(a)
	n, errn := strconv.Atoi(b)
	return i, n, erri == nil && errn == nil && i >= 1 && i <= n
}

// mine says whether this shard runs number k (from 0) of the parts of a split package, or of the other packages.
func (r *runner) mine(k int) bool { return k%r.shards == r.shard-1 }

type runner struct {
	n, atonce     int
	shard, shards int
	timeout       time.Duration
	tags          string
	skip          *regexp.Regexp // nil: nothing is left out
	out, err      io.Writer
}

// splitPkg is a package whose tests run in parts: its test binary and the tests of each part.
type splitPkg struct {
	path, dir, bin string
	parts          [][]string
}

func (r *runner) run(split, patterns []string) error {
	pkgs, rest, err := r.packages(split, patterns)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "ci-test-parts-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	// Every package is built and its division checked before a test of any of them runs.
	for i := range pkgs {
		p := &pkgs[i]
		p.bin = filepath.Join(tmp, fmt.Sprintf("split%d.test", i+1))
		if err := r.goCmd("test", "-c", "-race", "-tags", r.tags, "-o", p.bin, p.path).Run(); err != nil {
			return fmt.Errorf("go test -c %s: %w", p.path, err)
		}
		if p.parts, err = r.plan(*p); err != nil {
			return err
		}
	}

	var others []string
	for k, path := range rest {
		if r.mine(k) {
			others = append(others, path)
		}
	}
	errs := make([]error, len(pkgs)*r.n+1)
	var wg sync.WaitGroup
	if len(others) > 0 {
		wg.Go(func() {
			args := []string{"test", "-count=1", "-race", "-timeout", r.timeout.String(), "-tags", r.tags}
			if r.skip != nil {
				args = append(args, "-skip", r.skip.String())
			}
			if err := r.goCmd(append(args, others...)...).Run(); err != nil {
				errs[len(errs)-1] = fmt.Errorf("go test of the other packages: %w", err)
			}
		})
	}
	for k, p := range pkgs {
		running := make(chan struct{}, r.atonce)
		for i, tests := range p.parts {
			if !r.mine(i) {
				continue
			}
			wg.Go(func() {
				running <- struct{}{}
				defer func() { <-running }()
				slot := k*r.n + i
				name := fmt.Sprintf("%s (part %d of %d, %d tests)", p.path, i+1, len(p.parts), len(tests))
				partTmp := filepath.Join(tmp, fmt.Sprintf("%d-%d", k+1, i+1))
				if err := os.Mkdir(partTmp, 0o700); err != nil {
					errs[slot] = err
					return
				}
				start := time.Now()
				out, err := runPart(p.bin, p.dir, partTmp, tests, r.timeout)
				took := time.Since(start).Seconds()
				if err != nil {
					errs[slot] = fmt.Errorf("%s: %w", name, err)
					fmt.Fprintf(r.out, "%s\n%v\nFAIL\t%s\t%.3fs\n", failureOutput(out), err, name, took)
					return
				}
				fmt.Fprintf(r.out, "ok  \t%s\t%.3fs\n", name, took)
			})
		}
	}
	wg.Wait()
	return errors.Join(errs...)
}

// packages expands patterns to the packages to test and takes the split ones, which must be among them, each once,
// out of the list.
func (r *runner) packages(split, patterns []string) (pkgs []splitPkg, rest []string, err error) {
	rest, err = r.goList("{{.ImportPath}}", patterns...)
	if err != nil {
		return nil, nil, err
	}
	for _, s := range split {
		one, err := r.goList("{{.ImportPath}}\t{{.Dir}}", s)
		if err != nil {
			return nil, nil, err
		}
		if len(one) != 1 {
			return nil, nil, fmt.Errorf("-split %s is %d packages, want 1", s, len(one))
		}
		path, dir, _ := strings.Cut(one[0], "\t")
		i := slices.Index(rest, path)
		if i < 0 {
			return nil, nil, fmt.Errorf("%s is not one of the packages %s, or is split twice", path, strings.Join(patterns, " "))
		}
		rest = slices.Delete(rest, i, i+1)
		pkgs = append(pkgs, splitPkg{path: path, dir: dir})
	}
	return pkgs, rest, nil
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

// plan divides the tests of the package's binary over the parts and has the binary confirm the division.
func (r *runner) plan(p splitPkg) ([][]string, error) {
	list := func(pattern string) ([]string, error) {
		// -test.timeout does not cover a listing, which runs the package's init functions and TestMain.
		ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, p.bin, "-test.list", pattern)
		cmd.Dir, cmd.Stderr, cmd.WaitDelay = p.dir, r.err, grace
		out, err := cmd.Output()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("listing the tests of %s: killed, still running after %v: %w", p.path, r.timeout, errors.Join(ctx.Err(), err))
		}
		if err != nil {
			return nil, fmt.Errorf("listing the tests of %s: %w", p.path, err)
		}
		return lines(out), nil
	}
	all, err := list(".*")
	if err != nil {
		return nil, err
	}
	if r.skip != nil {
		all = slices.DeleteFunc(all, r.skip.MatchString)
	}
	if len(all) < r.n {
		return nil, fmt.Errorf("%s has %d tests, too few for %d parts", p.path, len(all), r.n)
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
	// progress is a line that go test without -v leaves out (a test started, went on, passed or was skipped), or a marker
	// byte: the one above, and the two that Go 1.27 puts around an error.
	progress = regexp.MustCompile(mark + `(?:=== |--- PASS: |--- SKIP: ).*\n|[` + mark + `\x0e\x0f]`)
	// turn is a line after which the output is that of the test named, or, with no name, of no known test.
	turn = regexp.MustCompile(mark + `(?:=== (?:RUN|CONT|NAME) +(\S*)|=== |--- )`)
	// logged is the first line of what t.Log or t.Skip wrote. An error starts with a marker byte and does not match.
	logged = regexp.MustCompile(`^    [^\s:]+\.go:\d+: `)
)

// passed is the tests and subtests that out says passed or were skipped.
func passed(out []byte) map[string]bool {
	done := map[string]bool{}
	for _, m := range result.FindAllSubmatch(out, -1) {
		done[string(m[1])] = true
	}
	return done
}

// failureOutput is the output of a failed part as it is printed. As under go test without -v, what a test that passed or
// was skipped logged is left out, but only where the log is plain to see: all other output stays, as do the logs of a test
// with no such result and of its subtests.
func failureOutput(out []byte) []byte {
	done := passed(out)
	var kept []byte
	test, inLog := "", false
	for line := range bytes.Lines(out) {
		if m := turn.FindAllSubmatch(line, -1); m != nil {
			test, inLog = string(m[len(m)-1][1]), false
		} else {
			top, _, _ := strings.Cut(test, "/")
			// A log goes on in lines indented further.
			inLog = done[top] && (logged.Match(line) || inLog && bytes.HasPrefix(line, []byte("        ")))
			if inLog {
				continue
			}
		}
		kept = append(kept, line...)
	}
	return progress.ReplaceAll(kept, nil)
}

// missing is the tests that out has no result of. A benchmark is listed with the tests and does not run.
func missing(tests []string, out []byte) []string {
	done := passed(out)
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
