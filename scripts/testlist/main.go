// Command testlist checks that a pull request loses no test and does not quietly make one skip, so that packages can be
// moved around safely.
//
//	testlist --base REF [--head REF] [--root DIR] [--body-file FILE]
//
// It compares the head (default HEAD) with the merge base of the head and --base. Both trees are read through git, so
// nothing has to be checked out and nothing in them is run.
//
// A test is a Test, Fuzz, Benchmark or Example function (go test's naming rules; TestMain is not one) in a _test.go
// file, listed by package directory. Build tags are ignored: every file counts. Files and directories that go test does
// not see (testdata, vendor, names starting with "." or "_") are left out, and so are nested modules. An Example counts
// only if it has an output comment, without which it is not run.
//
// It fails when:
//   - a test is gone from its package and no new copy of the name appears in another package (copies are counted);
//     a test that moved to another package is printed;
//   - a test that existed before now calls Skip, Skipf or SkipNow, itself or through a function or method of the same
//     package (methods are matched by name), and did not before;
//   - the build constraint of a test's file changed (the //go:build line, or a filename suffix such as _darwin).
//
// Its limits. It does NOT see:
//   - subtests (t.Run): a subtest that is removed or renamed goes unnoticed;
//   - a changed skip condition;
//   - another skip added to a test that already skips;
//   - a skip more than one call deep: helpers are followed one call deep;
//   - a skip in a helper that is passed as a value (t.Run("s", needsServer)) rather than called;
//   - a skip through another package;
//   - a skip through a local alias of the testing value (tb := t);
//   - a TestMain that does not run the tests.
//
// A line in the pull request body accepts all of these for one test, and needs a reason:
//
//	Tests-Removed: pkg.Name reason
//
// pkg is the package directory at the merge base. The body is read from --body-file, or else from the PR_BODY
// environment variable.
//
// Exit 0: ok. Exit 1: findings. Exit 2: usage, or something could not be read.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/doc"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const usageText = "usage: testlist --base REF [--head REF] [--root DIR] [--body-file FILE]"

func main() { os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr)) }

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("testlist", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "the git repository")
	base := fs.String("base", "", "the base branch")
	head := fs.String("head", "HEAD", "the head of the pull request")
	bodyFile := fs.String("body-file", "", "the pull request body (default: the PR_BODY environment variable)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *base == "" {
		fmt.Fprintln(stderr, usageText)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "testlist:", clean(err.Error()))
		return 2
	}
	body := getenv("PR_BODY")
	if *bodyFile != "" {
		b, err := os.ReadFile(*bodyFile)
		if err != nil {
			return fail(err)
		}
		body = string(b)
	}
	baseSHA, err := commit(*root, *base)
	if err != nil {
		return fail(err)
	}
	headSHA, err := commit(*root, *head)
	if err != nil {
		return fail(err)
	}
	out, err := git(*root, nil, "merge-base", baseSHA, headSHA)
	if err != nil {
		return fail(fmt.Errorf("no merge base of %s and %s (is the history complete?): %w", *base, *head, err))
	}
	mergeBase := strings.TrimSpace(string(out))
	before, err := list(*root, mergeBase)
	if err != nil {
		return fail(err)
	}
	after, err := list(*root, headSHA)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "testlist: merge base %.12s, head %.12s\n", mergeBase, headSHA)
	fmt.Fprintf(stdout, "testlist: %d tests at the merge base, %d at the head (all build tags; subtests started with t.Run are not seen)\n", len(before), len(after))
	return report(stdout, compare(before, after), body)
}

// test is one test function in one file.
type test struct {
	pkg, name, file string
	constraint      string // the file's build constraint, empty for none
	skips           bool
}

func (t test) key() string { return t.pkg + "." + t.name }

type pair struct{ old, new test }

type result struct {
	moved, skipping, constrained []pair
	lost                         []test
}

// compare pairs the tests of the two trees: first within a package, then by name across packages. What is left of
// before is lost.
func compare(before, after []test) (res result) {
	pairs, oldLeft, newLeft := match(before, after, test.key)
	moved, lost, _ := match(oldLeft, newLeft, func(t test) string { return t.name })
	res.moved, res.lost = moved, lost
	for _, p := range append(pairs, moved...) {
		if !p.old.skips && p.new.skips {
			res.skipping = append(res.skipping, p)
		}
		if p.old.constraint != p.new.constraint {
			res.constrained = append(res.constrained, p)
		}
	}
	return res
}

// match pairs tests that have the same group, one to one. The closest copies are paired first, so that a file which
// only stayed where it was is not reported as changed.
func match(before, after []test, group func(test) string) (pairs []pair, oldLeft, newLeft []test) {
	closeness := []func(a, b test) bool{
		func(a, b test) bool { return a.file == b.file && a.constraint == b.constraint && a.skips == b.skips },
		func(a, b test) bool { return a.constraint == b.constraint && a.skips == b.skips },
		func(a, b test) bool { return a.constraint == b.constraint },
		func(a, b test) bool { return a.file == b.file },
		func(a, b test) bool { return true },
	}
	free := map[string][]int{}
	for i, t := range after {
		free[group(t)] = append(free[group(t)], i)
	}
	used := make([]bool, len(after))
	done := make([]bool, len(before))
	for _, same := range closeness {
		for i, t := range before {
			if done[i] {
				continue
			}
			for _, j := range free[group(t)] {
				if !used[j] && same(t, after[j]) {
					pairs = append(pairs, pair{t, after[j]})
					used[j], done[i] = true, true
					break
				}
			}
		}
	}
	for i, t := range before {
		if !done[i] {
			oldLeft = append(oldLeft, t)
		}
	}
	for i, t := range after {
		if !used[i] {
			newLeft = append(newLeft, t)
		}
	}
	return pairs, oldLeft, newLeft
}

type finding struct{ key, text string }

// report prints the moves and findings and returns the exit code.
func report(w io.Writer, res result, body string) int {
	var found []finding
	for _, t := range res.lost {
		found = append(found, finding{t.key(), fmt.Sprintf("removed: %s (was in %s)", t.key(), t.file)})
	}
	for _, p := range res.skipping {
		found = append(found, finding{p.old.key(), fmt.Sprintf("now skips: %s (in %s)", p.old.key(), p.new.file)})
	}
	for _, p := range res.constrained {
		found = append(found, finding{p.old.key(), fmt.Sprintf("build constraint changed: %s: %s in %s, now %s in %s",
			p.old.key(), orNone(p.old.constraint), p.old.file, orNone(p.new.constraint), p.new.file)})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].text < found[j].text })
	var moves []string
	for _, p := range res.moved {
		moves = append(moves, fmt.Sprintf("moved: %s: %s -> %s", p.old.name, p.old.pkg, p.new.pkg))
	}
	sort.Strings(moves)
	for _, m := range moves {
		fmt.Fprintln(w, clean(m))
	}

	accepted, noReason := removedLines(body)
	for _, l := range noReason {
		fmt.Fprintf(w, "NOT ACCEPTED, no reason given: %s\n", clean(l))
	}
	var failed, passed []string
	used := map[string]bool{}
	for _, f := range found {
		if reason, ok := accepted[f.key]; ok {
			used[f.key] = true
			passed = append(passed, fmt.Sprintf("%s\n      reason: %s", clean(f.text), clean(reason)))
		} else {
			failed = append(failed, f.key)
			fmt.Fprintln(w, "FAIL "+clean(f.text))
		}
	}
	if len(passed) > 0 {
		fmt.Fprintf(w, "\n==== ACCEPTED by Tests-Removed lines in the pull request body: check these ====\n")
		for _, p := range passed {
			fmt.Fprintln(w, "  * "+p)
		}
		fmt.Fprintln(w, "====")
	}
	var unused []string
	for key := range accepted {
		if !used[key] {
			unused = append(unused, key)
		}
	}
	sort.Strings(unused)
	for _, key := range unused {
		fmt.Fprintf(w, "note: Tests-Removed: %s matches nothing\n", clean(key))
	}
	if len(failed) == 0 {
		fmt.Fprintln(w, "testlist: ok")
		return 0
	}
	slices.Sort(failed)
	fmt.Fprintln(w, "\nIf this is intended, add these lines to the pull request body, each with its reason:")
	for _, key := range slices.Compact(failed) {
		fmt.Fprintf(w, "  Tests-Removed: %s <reason>\n", clean(key))
	}
	return 1
}

func orNone(c string) string {
	if c == "" {
		return "no constraint"
	}
	return "[" + c + "]"
}

// clean keeps text from the pull request on one line, so that it cannot pose as output or as a workflow command.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
}

var (
	htmlComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	removedLine = regexp.MustCompile(`^Tests-Removed:[ \t]*(\S*)(.*)$`)
)

// removedLines reads the body's Tests-Removed lines: the reason by pkg.Name, and the lines that lack a reason. A line
// inside an HTML comment does not show on the page and does not count.
func removedLines(body string) (accepted map[string]string, noReason []string) {
	accepted = map[string]string{}
	for _, line := range strings.Split(htmlComment.ReplaceAllString(body, ""), "\n") {
		line = strings.TrimRight(line, " \t\r")
		m := removedLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		key, reason := strings.Trim(m[1], "`"), strings.TrimSpace(m[2])
		// "<reason>" is the text this program prints to be replaced.
		if reason == "<reason>" || !strings.ContainsFunc(reason, unicode.IsLetter) {
			noReason = append(noReason, line)
			continue
		}
		accepted[key] = reason
	}
	return accepted, noReason
}

func git(root string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	cmd.Stdin = stdin
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errOut.String()))
	}
	return out.Bytes(), nil
}

func commit(root, ref string) (string, error) {
	out, err := git(root, nil, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%q is not a commit: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

type source struct{ path, oid string }

// list returns the tests in the tree of a commit.
func list(root, rev string) ([]test, error) {
	out, err := git(root, nil, "ls-tree", "-r", "-z", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	dirs := map[string][]source{}
	hasTests := map[string]bool{}
	entries := strings.Split(string(out), "\x00")
	// The directories with their own go.mod: ./... of the root module does not reach into them.
	modules := map[string]bool{}
	for _, entry := range entries {
		if meta, p, ok := strings.Cut(entry, "\t"); ok && strings.HasPrefix(meta, "100") && path.Base(p) == "go.mod" && p != "go.mod" {
			modules[path.Dir(p)] = true
		}
	}
	for _, entry := range entries {
		meta, p, ok := strings.Cut(entry, "\t")
		f := strings.Fields(meta)
		// Regular files only: not links, not submodules.
		if !ok || len(f) != 3 || !strings.HasPrefix(f[0], "100") || !strings.HasSuffix(p, ".go") || ignored(p) || nested(p, modules) {
			continue
		}
		dir := path.Dir(p)
		dirs[dir] = append(dirs[dir], source{p, f[2]})
		if strings.HasSuffix(p, "_test.go") {
			hasTests[dir] = true
		}
	}
	var want []source
	for dir := range hasTests {
		want = append(want, dirs[dir]...)
	}
	sort.Slice(want, func(i, j int) bool { return want[i].path < want[j].path })
	contents, err := blobs(root, want)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var files []parsed
	for i, s := range want {
		f, err := parser.ParseFile(fset, s.path, contents[i], parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("at %.12s: %w", rev, err)
		}
		files = append(files, parsed{s.path, f})
	}
	return tests(files), nil
}

// nested reports whether the path belongs to one of the nested modules.
func nested(p string, modules map[string]bool) bool {
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		if modules[dir] {
			return true
		}
	}
	return false
}

// ignored reports whether go test leaves the path out.
func ignored(p string) bool {
	parts := strings.Split(p, "/")
	for i, e := range parts {
		if strings.HasPrefix(e, ".") || strings.HasPrefix(e, "_") {
			return true
		}
		if i < len(parts)-1 && (e == "testdata" || e == "vendor") {
			return true
		}
	}
	return false
}

// blobs reads the objects with one git process.
func blobs(root string, want []source) ([][]byte, error) {
	var in strings.Builder
	for _, s := range want {
		in.WriteString(s.oid + "\n")
	}
	out, err := git(root, strings.NewReader(in.String()), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	r := bufio.NewReader(bytes.NewReader(out))
	contents := make([][]byte, len(want))
	for i, s := range want {
		header, err := r.ReadString('\n')
		f := strings.Fields(header)
		if err != nil || len(f) != 3 || f[1] != "blob" {
			return nil, fmt.Errorf("cannot read %s: %q", s.path, header)
		}
		size, err := strconv.Atoi(f[2])
		if err != nil {
			return nil, err
		}
		b := make([]byte, size+1) // the content and a newline
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, errors.New("short read of " + s.path)
		}
		contents[i] = b[:size]
	}
	return contents, nil
}

type parsed struct {
	path string
	file *ast.File
}

// tests lists the test functions of the files and says which of them skip.
func tests(files []parsed) []test {
	// The functions and methods that call Skip themselves, by directory and package name. A name declared in several files (one per
	// platform) skips if any of them does.
	skippers := map[[2]string]bool{}
	for _, p := range files {
		testingName := importName(p.file, "testing")
		for _, d := range p.file.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && skipsDirectly(fn, testingName) {
				skippers[[2]string{path.Dir(p.path) + " " + p.file.Name.Name, fn.Name.Name}] = true
			}
		}
	}
	var out []test
	for _, p := range files {
		if !strings.HasSuffix(p.path, "_test.go") {
			continue
		}
		dir := path.Dir(p.path)
		testingName := importName(p.file, "testing")
		cons := buildConstraint(p.path, p.file)
		imports := importNames(p.file)
		runnable := map[string]bool{} // the examples go test runs
		for _, ex := range doc.Examples(p.file) {
			runnable["Example"+ex.Name] = ex.Output != "" || ex.EmptyOutput
		}
		for _, fn := range functions(p.file) {
			if !isTest(fn, testingName) || strings.HasPrefix(fn.Name.Name, "Example") && !runnable[fn.Name.Name] {
				continue
			}
			skips := skipsDirectly(fn, testingName)
			ast.Inspect(fn, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if name := calledName(call, imports); name != "" && skippers[[2]string{dir + " " + p.file.Name.Name, name}] {
						skips = true
					}
				}
				return true
			})
			out = append(out, test{pkg: dir, name: fn.Name.Name, file: p.path, constraint: cons, skips: skips})
		}
	}
	return out
}

// functions are the file's top-level functions, without methods.
func functions(f *ast.File) []*ast.FuncDecl {
	var out []*ast.FuncDecl
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil {
			out = append(out, fn)
		}
	}
	return out
}

func calledName(call *ast.CallExpr, imports map[string]bool) string {
	fun := call.Fun
	switch f := fun.(type) { // a generic function with its type arguments
	case *ast.IndexExpr:
		fun = f.X
	case *ast.IndexListExpr:
		fun = f.X
	}
	if id, ok := fun.(*ast.Ident); ok {
		return id.Name
	}
	if sel, ok := fun.(*ast.SelectorExpr); ok {
		if x, ok := sel.X.(*ast.Ident); !ok || !imports[x.Name] {
			return sel.Sel.Name
		}
	}
	return ""
}

var majorVersion = regexp.MustCompile(`/v[0-9]+$`)

// importNames are the names of the file's imports, guessed from the path when not given.
func importNames(f *ast.File) map[string]bool {
	names := map[string]bool{}
	for _, imp := range f.Imports {
		if imp.Name != nil {
			names[imp.Name.Name] = true
		} else if p, err := strconv.Unquote(imp.Path.Value); err == nil {
			name, _, _ := strings.Cut(path.Base(majorVersion.ReplaceAllString(p, "")), ".")
			names[strings.TrimPrefix(name, "go-")] = true
		}
	}
	return names
}

func importName(f *ast.File, importPath string) string {
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == importPath {
			if imp.Name != nil {
				return imp.Name.Name
			}
			return path.Base(importPath)
		}
	}
	return ""
}

// testingType returns T, B, F, M or TB when the expression is that type of package testing.
func testingType(e ast.Expr, testingName string) string {
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	if testingName == "." {
		if id, ok := e.(*ast.Ident); ok {
			return id.Name
		}
		return ""
	}
	if sel, ok := e.(*ast.SelectorExpr); ok {
		if x, ok := sel.X.(*ast.Ident); ok && x.Name == testingName {
			return sel.Sel.Name
		}
	}
	return ""
}

// skipsDirectly reports whether the function, closures included, calls Skip, Skipf or SkipNow on a testing parameter
// or on a field named t or tb (a test helper struct's w.t).
func skipsDirectly(fn *ast.FuncDecl, testingName string) bool {
	params := map[string]bool{}
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncType:
			for _, field := range n.Params.List {
				switch testingType(field.Type, testingName) {
				case "T", "B", "F", "TB":
					for _, name := range field.Names {
						params[name.Name] = true
					}
				}
			}
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				var onTesting bool
				switch x := sel.X.(type) {
				case *ast.Ident:
					onTesting = params[x.Name]
				case *ast.SelectorExpr:
					onTesting = x.Sel.Name == "t" || x.Sel.Name == "tb"
				}
				if onTesting && (sel.Sel.Name == "Skip" || sel.Sel.Name == "Skipf" || sel.Sel.Name == "SkipNow") {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// isTest applies go test's naming rules.
func isTest(fn *ast.FuncDecl, testingName string) bool {
	name := fn.Name.Name
	// TestMain(m *testing.M) runs the tests and is not one.
	if name == "TestMain" && len(fn.Type.Params.List) == 1 && testingType(fn.Type.Params.List[0].Type, testingName) == "M" {
		return false
	}
	for _, prefix := range []string{"Test", "Fuzz", "Benchmark", "Example"} {
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		if r, _ := utf8.DecodeRuneInString(rest); rest != "" && unicode.IsLower(r) {
			return false
		}
		if prefix == "Example" {
			return fn.Type.Params.NumFields() == 0 && fn.Type.Results.NumFields() == 0
		}
		return fn.Type.Params.NumFields() == 1
	}
	return false
}

// The filename suffixes go build reads as constraints (go/build does not export its lists).
var (
	knownOS   = strings.Fields("aix android darwin dragonfly freebsd hurd illumos ios js linux nacl netbsd openbsd plan9 solaris wasip1 windows zos")
	knownArch = strings.Fields("386 amd64 amd64p32 arm armbe arm64 arm64be loong64 mips mipsle mips64 mips64le mips64p32 mips64p32le ppc ppc64 ppc64le riscv riscv64 s390 s390x sparc sparc64 wasm")
)

// buildConstraint describes what limits when the file is built.
func buildConstraint(file string, f *ast.File) string {
	var goBuild, plusBuild []string
	for _, group := range f.Comments {
		if group.Pos() >= f.Package {
			break
		}
		for _, c := range group.List {
			expr, err := constraint.Parse(c.Text)
			if err != nil {
				continue
			}
			if constraint.IsGoBuild(c.Text) {
				goBuild = append(goBuild, "//go:build "+expr.String())
			} else {
				plusBuild = append(plusBuild, "// +build "+expr.String())
			}
		}
	}
	parts := goBuild
	if len(parts) == 0 {
		parts = plusBuild
	}
	// name_GOOS_GOARCH_test.go: what comes before the first underscore is never a constraint.
	name, _, _ := strings.Cut(path.Base(file), ".") // as go/build does
	name = strings.TrimSuffix(name, "_test")
	words := strings.Split(name, "_")[1:]
	n := len(words)
	switch {
	case n >= 2 && slices.Contains(knownOS, words[n-2]) && slices.Contains(knownArch, words[n-1]):
		parts = append(parts, "filename _"+words[n-2]+"_"+words[n-1])
	case n >= 1 && (slices.Contains(knownOS, words[n-1]) || slices.Contains(knownArch, words[n-1])):
		parts = append(parts, "filename _"+words[n-1])
	}
	return strings.Join(parts, ", ")
}
