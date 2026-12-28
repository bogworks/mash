// Command ci-test-changed runs the tests a change can affect: the push job of
// ci.yml, test (changed) (ADR 0274). The merge queue runs the full suite; this
// is the early answer, not the gate.
//
//	ci-test-changed [-n] <base revision>
//
// It runs in the root of a checkout and compares HEAD with <base revision>. It
// prints one line for each package it chose and why, then runs their tests
// with the race detector (-n: it prints the commands and runs nothing).
// cmd/mashctl and internal/endpoint run through scripts/ci-test-parts of the
// checkout, in four processes each (ADR 0285).
//
// Exit status: 0 the tests passed (or there are none to run), 1 a test failed,
// 3 the change needs the full suite, which the caller runs. Every doubt is a 3.
//
// The rule, for each changed path:
//
//   - go.mod, go.sum, .github/ and this command: the full suite.
//   - A Go file, a file a package embeds, or a data file inside a package's
//     folder under cmd/ or internal/ or under testdata/ at the root: that package, and every package whose
//     build or tests import it, directly or not, with or without the policy
//     tag. For a Go file that is no test, also the packages whose tests name
//     its folder, as a test that builds a command does.
//   - A Markdown file, or a file under one of knownTops: the packages whose
//     tests name the path or a folder above it.
//   - Anything else: the full suite.
//
// A Go file at the root or under cmd/, example/, internal/ or scripts/ that is
// no test also runs treeTests, which read the whole tree and so import nothing of what they check
// (ADR 0291).
//
// cmd/mashctl runs without the tests slowTests matches, except those defined in
// a test file the change touches. The policy build is tested only when a
// file only that build compiles changed, or internal/policycheck or
// internal/features did.
//
// CI builds this one file from the base revision, so it uses the standard
// library only and must stay the only non-test file of its package.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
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
)

const (
	self     = "scripts/ci-test-changed/"
	mashctl  = "cmd/mashctl"
	endpoint = "internal/endpoint"
	// slowTests are the tests of cmd/mashctl a push skips. It is a list of
	// what to skip, so a new test runs unless its name matches.
	slowTests = `^(TestEndpoint|TestStrict|TestConformance$)`
)

var (
	slow = regexp.MustCompile(slowTests)
	// knownTops are the folders whose files are read by the tests that name
	// them, and compiled into nothing.
	knownTops = []string{"spec/", "docs/", "plugin/", "skills/", "contracts/", "scripts/", ".claude-plugin/", "changelog.d/", "ci/"}
	// policyPackages are the ones the full suite tests with the policy tag
	// (.github/actions/go-test).
	policyPackages = []string{mashctl, "internal/policycheck", "internal/features"}
	// treeTests are the tests that read the source files of the whole tree. A
	// new one is added here; main_test.go checks that each is there.
	// TestWhatTheDoorOffers reads no source: it runs with the door's other test.
	treeTests = []treeTest{
		{"cmd/mash", "TestNoForeignToolInSource"},
		{"internal/ctlkeys", "TestAccountWritersAreListed"},
		{endpoint, "TestS5AT010_ImportBansAndConstructionCount"},
		{"internal/mashdoor", "TestWhoImportsTheDoor"},
		{"internal/mashdoor", "TestWhatTheDoorOffers"},
		{"internal/natsfixture", "TestNoReleaseCodeImportsFixture"},
		{"internal/portable", "TestPortableCode"},
		{"internal/release", "TestAT018NoZoneTokensOutsideTheAllowList"},
	}
)

// treeTest is one test and the folder of its package.
type treeTest struct{ pkg, test string }

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ci-test-changed", flag.ContinueOnError)
	fs.SetOutput(stderr)
	printOnly := fs.Bool("n", false, "print the commands and run nothing")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: ci-test-changed [-n] <base revision>")
		return 2
	}
	p, err := choose(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stdout, "the full suite: %v\n", err)
		return 3
	}
	for _, l := range p.lines {
		fmt.Fprintln(stdout, l)
	}
	if p.full != "" {
		fmt.Fprintf(stdout, "the full suite: %s\n", p.full)
		return 3
	}
	if len(p.commands) == 0 {
		fmt.Fprintln(stdout, "no package to test")
	}
	code := 0
	for _, c := range p.commands {
		fmt.Fprintf(stdout, "+ %s\n", strings.Join(c, " "))
		if *printOnly {
			continue
		}
		cmd := exec.Command(c[0], c[1:]...)
		cmd.Stdout, cmd.Stderr = stdout, stderr
		if err := cmd.Run(); err != nil { // the rest still runs, so one push shows every failure
			fmt.Fprintf(stdout, "failed: %v\n", err)
			code = 1
		}
	}
	return code
}

// plan is what a change needs: the full suite and why, or the commands to run.
type plan struct {
	full     string
	lines    []string // one per chosen package, and per path that chose none
	commands [][]string
}

func choose(base string) (plan, error) {
	out, err := output("git", "diff", "--no-renames", "--name-only", "-z", base, "HEAD")
	if err != nil {
		return plan{}, err
	}
	var paths []string
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return plan{full: "no path changed"}, nil
	}
	for _, p := range paths {
		if p == "go.mod" || p == "go.sum" || strings.HasPrefix(p, ".github/") || strings.HasPrefix(p, self) {
			return plan{full: p + " changed"}, nil
		}
	}
	pkgs, err := list()
	if err != nil {
		return plan{}, err
	}

	var pl plan
	changed := map[string][]string{} // package -> its changed files
	read := map[string]bool{}        // paths a test may read by name -> whether a package is chosen for it
	folders := map[string]bool{}     // folders of the changed Go files that are no tests
	for _, p := range paths {
		owners, byName, ok := classify(p, pkgs)
		if !ok {
			return plan{full: p + ": no rule for this path"}, nil
		}
		for _, o := range owners {
			changed[o] = append(changed[o], p)
		}
		if byName {
			read[p] = len(owners) > 0
		} else if !strings.HasSuffix(p, "_test.go") {
			folders[path.Dir(p)] = true
		}
	}

	why := map[string]string{}
	var queue []string
	for _, d := range sortedKeys(changed) {
		why[d] = "changed: " + changed[d][0]
		if n := len(changed[d]) - 1; n > 0 {
			why[d] += fmt.Sprintf(" and %d more", n)
		}
		queue = append(queue, d)
	}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		for _, i := range sortedKeys(pkgs) {
			if why[i] == "" && pkgs[i].imports[d] {
				why[i] = "imports " + d
				queue = append(queue, i)
			}
		}
	}
	// An import in a test reaches that package's tests and no further: whoever
	// imports the package does not get its tests.
	built := sortedKeys(why)
	for _, i := range sortedKeys(pkgs) {
		for _, d := range built {
			if why[i] == "" && pkgs[i].testImports[d] {
				why[i] = "its tests import " + d
			}
		}
	}
	if len(read)+len(folders) > 0 {
		names, err := namedPaths(pkgs)
		if err != nil {
			return plan{}, err
		}
		for _, f := range sortedKeys(folders) {
			for d, n := range names {
				if why[d] == "" && n[f] {
					why[d] = "its tests name " + f
				}
			}
		}
		for _, p := range sortedKeys(read) {
			found := read[p]
			for _, d := range sortedKeys(names) {
				if !names[d].match(p) {
					continue
				}
				found = true
				if why[d] == "" {
					why[d] = "its tests name " + p
				}
			}
			if !found {
				pl.lines = append(pl.lines, p+": no test names it")
			}
		}
	}

	policy := false
	for _, p := range paths {
		if strings.HasPrefix(p, "internal/policycheck/") || strings.HasPrefix(p, "internal/features/") || policyOnly(base, p) || policyOnly("HEAD", p) {
			policy = true
		}
	}
	var plain, tagged []string
	for _, d := range sortedKeys(why) {
		note := ""
		if d == mashctl {
			note = " (without " + slowTests + ")"
		}
		pl.lines = append(pl.lines, d+": "+why[d]+note)
		if d != mashctl && pkgs[d].plain {
			plain = append(plain, "./"+d)
		}
		if policy && slices.Contains(policyPackages, d) {
			pl.lines = append(pl.lines, d+", policy tag: the change touches the policy build"+note)
			if d != mashctl {
				tagged = append(tagged, "./"+d)
			}
		}
	}
	goTest := func(args ...string) {
		pl.commands = append(pl.commands, append([]string{"go", "test", "-count=1", "-race", "-timeout", "30m"}, args...))
	}
	// inParts is goTest with the tests of one package of args in four processes.
	inParts := func(split string, args ...string) {
		pl.commands = append(pl.commands, append([]string{"go", "run", "./scripts/ci-test-parts", "-split", "./" + split, "-parts", "4", "-timeout", "30m"}, args...))
	}
	switch {
	case slices.Contains(plain, "./"+endpoint):
		inParts(endpoint, plain...)
	case len(plain) > 0:
		goTest(plain...)
	}
	if why[mashctl] != "" {
		slowPlain, slowTagged, err := slowTestsIn(changed[mashctl], pkgs[mashctl])
		if err != nil {
			return plan{}, err
		}
		inParts(mashctl, "-skip", slowTests, "./"+mashctl)
		if len(slowPlain) > 0 {
			pl.lines = append(pl.lines, mashctl+", also "+strings.Join(slowPlain, " ")+": in a changed test file")
			goTest("-run", "^("+strings.Join(slowPlain, "|")+")$", "./"+mashctl)
		}
		if policy {
			inParts(mashctl, "-tags", "policy", "-skip", slowTests, "./"+mashctl)
			if len(slowTagged) > 0 {
				pl.lines = append(pl.lines, mashctl+", policy tag, also "+strings.Join(slowTagged, " ")+": in a changed test file")
				goTest("-tags", "policy", "-run", "^("+strings.Join(slowTagged, "|")+")$", "./"+mashctl)
			}
		}
	}
	if len(tagged) > 0 {
		goTest(append([]string{"-tags", "policy"}, tagged...)...)
	}
	if slices.ContainsFunc(paths, treeSource) {
		var names, dirs []string
		for _, tt := range treeTests {
			// A chosen package runs all its tests already.
			if why[tt.pkg] == "" && pkgs[tt.pkg] != nil {
				pl.lines = append(pl.lines, tt.pkg+", "+tt.test+": reads the whole tree")
				names = append(names, tt.test)
				if !slices.Contains(dirs, "./"+tt.pkg) {
					dirs = append(dirs, "./"+tt.pkg)
				}
			}
		}
		if len(dirs) > 0 {
			goTest(append([]string{"-run", "^(" + strings.Join(names, "|") + ")$"}, dirs...)...)
		}
	}
	return pl, nil
}

// treeSource says whether treeTests read the changed path p.
func treeSource(p string) bool {
	return (path.Dir(p) == "." || slices.ContainsFunc([]string{"cmd/", "example/", "internal/", "scripts/"}, func(t string) bool { return strings.HasPrefix(p, t) })) &&
		strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go")
}

// classify says which packages a changed path is part of, and whether tests
// may read it by name. ok is false for a path the rule does not know.
func classify(p string, pkgs map[string]*pkg) (owners []string, byName, ok bool) {
	rootData := strings.HasPrefix(p, "testdata/") // of the package at the root
	inData := rootData || strings.Contains(p, "/testdata/")
	code := strings.HasSuffix(p, ".go") && !inData
	if code && pkgs[path.Dir(p)] != nil {
		return []string{path.Dir(p)}, false, true
	}
	for _, d := range sortedKeys(pkgs) {
		if pkgs[d].embeds[p] {
			owners = append(owners, d)
		}
	}
	markdown := strings.HasSuffix(p, ".md")
	if len(owners) == 0 && !code && (inData || !markdown) && (strings.HasPrefix(p, "cmd/") || strings.HasPrefix(p, "internal/")) {
		for d := path.Dir(p); d != "." && len(owners) == 0; d = path.Dir(d) {
			if pkgs[d] != nil {
				owners = []string{d}
			}
		}
	}
	if len(owners) == 0 && !code && rootData && pkgs["."] != nil {
		owners = []string{"."}
	}
	switch {
	case len(owners) > 0:
		return owners, true, true
	case code && !strings.HasPrefix(p, "docs/"):
		return nil, false, false // its package is gone, or neither build compiles it
	case markdown || slices.ContainsFunc(knownTops, func(t string) bool { return strings.HasPrefix(p, t) }):
		return nil, true, true
	}
	return nil, false, false
}

// pkg is a package of the module, over the plain and the policy build.
type pkg struct {
	plain       bool            // the plain build has it
	imports     map[string]bool // folders of the module's packages it imports
	testImports map[string]bool // the same for its tests
	embeds      map[string]bool
	tests       map[string]bool // test files either build compiles
	plainTests  map[string]bool // test files the plain build compiles
	policyTests map[string]bool // test files the policy build compiles
}

// list returns the module's packages by folder ("." for the root), as go test
// -race sees them: -race for what only the race build compiles, -test for the
// files a test embeds.
func list() (map[string]*pkg, error) {
	mod, err := output("go", "list", "-m")
	if err != nil {
		return nil, err
	}
	module := strings.TrimSpace(string(mod))
	folder := func(importPath string) (string, bool) {
		if importPath == module {
			return ".", true
		}
		return strings.CutPrefix(importPath, module+"/")
	}
	pkgs := map[string]*pkg{}
	for _, tags := range []string{"", "policy"} {
		out, err := output("go", "list", "-race", "-test", "-tags", tags, "-json=ImportPath,ForTest,Match,Imports,TestImports,XTestImports,TestGoFiles,XTestGoFiles,EmbedFiles,TestEmbedFiles,XTestEmbedFiles", "./...")
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for {
			var l struct {
				ImportPath, ForTest                         string
				Match, Imports, TestImports, XTestImports   []string
				TestGoFiles, XTestGoFiles                   []string
				EmbedFiles, TestEmbedFiles, XTestEmbedFiles []string
			}
			if err := dec.Decode(&l); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return nil, fmt.Errorf("go list: %w", err)
			}
			if l.ForTest != "" || len(l.Match) == 0 {
				continue // what -test adds: packages rebuilt for a test, and the generated ones no pattern matched
			}
			d, ok := folder(l.ImportPath)
			if !ok {
				return nil, fmt.Errorf("go list: %s is outside %s", l.ImportPath, module)
			}
			p := pkgs[d]
			if p == nil {
				p = &pkg{imports: map[string]bool{}, testImports: map[string]bool{}, embeds: map[string]bool{}, tests: map[string]bool{}, plainTests: map[string]bool{}, policyTests: map[string]bool{}}
				pkgs[d] = p
			}
			p.plain = p.plain || tags == ""
			for _, i := range l.Imports {
				if f, ok := folder(i); ok {
					p.imports[f] = true
				}
			}
			for _, i := range slices.Concat(l.TestImports, l.XTestImports) {
				if f, ok := folder(i); ok {
					p.testImports[f] = true
				}
			}
			for _, f := range slices.Concat(l.EmbedFiles, l.TestEmbedFiles, l.XTestEmbedFiles) {
				p.embeds[path.Join(d, f)] = true
			}
			for _, f := range slices.Concat(l.TestGoFiles, l.XTestGoFiles) {
				p.tests[path.Join(d, f)] = true
				if tags == "" {
					p.plainTests[path.Join(d, f)] = true
				} else {
					p.policyTests[path.Join(d, f)] = true
				}
			}
		}
	}
	return pkgs, nil
}

// policyOnly says whether the Go file p at revision rev is compiled here with
// the policy tag and not without it.
func policyOnly(rev, p string) bool {
	if !strings.HasSuffix(p, ".go") {
		return false
	}
	src, err := output("git", "show", rev+":"+p)
	if err != nil {
		return false // not in this revision: added or deleted
	}
	compiled := func(tags ...string) bool {
		c := build.Default
		c.BuildTags = append(tags, "race")
		c.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(src)), nil }
		ok, err := c.MatchFile(path.Dir(p), path.Base(p))
		return ok && err == nil
	}
	return compiled("policy") && !compiled()
}

// slowTestsIn returns the tests slowTests skips that the changed files of
// cmd/mashctl define: those of the plain build and those of the policy build.
func slowTestsIn(files []string, p *pkg) (plain, tagged []string, err error) {
	for _, f := range files {
		if !p.tests[f] {
			continue // not a test file, deleted, or compiled by neither build
		}
		file, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, nil, err
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !slow.MatchString(fn.Name.Name) {
				continue
			}
			if p.plainTests[f] {
				plain = append(plain, fn.Name.Name)
			}
			if p.policyTests[f] {
				tagged = append(tagged, fn.Name.Name)
			}
		}
	}
	sort.Strings(plain)
	sort.Strings(tagged)
	return plain, tagged, nil
}

// named is the set of paths a package's tests name, from the root of the
// repository: a file or a pattern, and with true also a folder.
type named map[string]bool

func (n named) match(p string) bool {
	if _, ok := n[p]; ok {
		return true
	}
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		if n[d] {
			return true
		}
	}
	for t := range n {
		if strings.Contains(t, "*") {
			if ok, _ := path.Match(t, p); ok {
				return true
			}
		}
	}
	return false
}

var (
	pathText = regexp.MustCompile(`[A-Za-z0-9_./*-]+`)
	shellVar = regexp.MustCompile(`\$\w+`)
	onlyDots = regexp.MustCompile(`^[./]*$`)
)

// add records the paths in text, which a test in folder dir holds. A path is
// read both from dir (where go test runs) and from the root, without its
// leading "../". A single word is a folder only when it is the whole text, so
// prose about docs names nothing.
func (n named) add(dir, text string) {
	text = shellVar.ReplaceAllString(text, " ")
	for _, t := range pathText.FindAllString(text, -1) {
		folder := t == text || strings.Contains(t, "/")
		t = strings.TrimRight(t, ".")
		if onlyDots.MatchString(t) || strings.HasPrefix(t, "*") {
			continue // no name at all, or a pattern for any file
		}
		for _, name := range []string{path.Join(dir, t), path.Clean("/" + t)[1:]} {
			n[name] = n[name] || folder
		}
	}
}

// namedPaths reads the string literals of every package's tests, with the
// words of a filepath.Join put together, and the shell tests (*_test.sh) those
// name.
func namedPaths(pkgs map[string]*pkg) (map[string]named, error) {
	out, err := output("git", "ls-files", "-z", "--", "*_test.sh")
	if err != nil {
		return nil, err
	}
	shellTests := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	names := map[string]named{}
	for d, p := range pkgs {
		n := named{}
		for f := range p.tests {
			file, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			joined := map[ast.Expr]bool{}
			ast.Inspect(file, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.ImportSpec:
					return false
				case *ast.CallExpr:
					if s, ok := node.Fun.(*ast.SelectorExpr); !ok || s.Sel.Name != "Join" {
						return true
					}
					var words []string
					for _, a := range append(slices.Clone(node.Args), nil) {
						if w, ok := literal(a); ok {
							joined[a] = true
							words = append(words, w)
							continue
						}
						if len(words) > 0 {
							n.add(d, strings.Join(words, "/"))
						}
						words = nil
					}
				case *ast.BasicLit:
					if w, ok := literal(node); ok && !joined[node] {
						n.add(d, w)
					}
				}
				return true
			})
		}
		for _, sh := range shellTests {
			if _, ok := n[sh]; ok {
				b, err := os.ReadFile(sh)
				if err != nil {
					return nil, err
				}
				n.add(path.Dir(sh), string(b))
			}
		}
		names[d] = n
	}
	return names, nil
}

func literal(e ast.Expr) (string, bool) {
	l, ok := e.(*ast.BasicLit)
	if !ok || l.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(l.Value)
	return s, err == nil
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// output runs a command and returns its standard output; its error carries
// what the command said.
func output(name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
