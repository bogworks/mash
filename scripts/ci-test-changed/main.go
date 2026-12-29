// Command ci-test-changed runs the tests a change is most likely to break: the push job of ci.yml, test (changed)
// (ADR 0274), after it built and vetted the whole tree. The merge queue runs the full suite; this is the early answer,
// not the gate.
//
//	ci-test-changed [-n] <base revision>
//
// It runs in the root of a checkout and compares HEAD with <base revision>. It prints what it chose and why, then runs
// the tests without the race detector (-n: it prints the commands and runs nothing).
//
// Exit status: 0 the tests passed (or there are none to run), 1 a test failed or the choice itself failed, 2 usage.
//
// The rule:
//
//   - Chosen are the packages a changed path is part of (a Go file, an embedded file, a data file inside a package's
//     folder under cmd/ or internal/ or under testdata/ at the root), and the packages whose tests name a changed file
//     that is no Go file, or a folder above it. The packages that import a chosen one are not.
//   - In a long package (longPackages) only the tests, examples and fuzz targets defined in changed test files run.
//   - When a file only the policy build compiles, or internal/policycheck or internal/features, changed: the chosen of
//     those two packages also with the policy tag, and in cmd/mashctl the tests of the changed test files that only the
//     policy build compiles.
//   - For a path no rule knows (go.mod, go.sum, a file of a package that is gone) nothing runs, and a line says so.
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

const mashctl = "cmd/mashctl"

var (
	// longPackages are the folders of the packages whose full tests take too long for a push.
	longPackages = []string{".", "cmd/mash", mashctl, "internal/endpoint", "scripts/releasecheck"}
	// policyPackages are tested whole with the policy tag when the change touches the policy build.
	policyPackages = []string{"internal/features", "internal/policycheck"}
	// testName is the name of a test, an example or a fuzz target.
	testName = regexp.MustCompile(`^(Test|Example|Fuzz)($|[^a-z])`)
)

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
		fmt.Fprintf(stderr, "ci-test-changed: cannot choose the tests: %v\n", err)
		return 1
	}
	for _, l := range p.lines {
		fmt.Fprintln(stdout, l)
	}
	if len(p.commands) == 0 {
		fmt.Fprintln(stdout, "no test to run")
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

// plan is what a change needs: the lines that say why, and the commands to run.
type plan struct {
	lines    []string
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
	pkgs, err := list()
	if err != nil {
		return plan{}, err
	}

	var pl plan
	changed := map[string][]string{} // package -> its changed files
	read := map[string]bool{}        // paths a test may read by name -> whether a package is chosen for it
	for _, p := range paths {
		owners, byName := classify(p, pkgs)
		for _, o := range owners {
			changed[o] = append(changed[o], p)
		}
		if byName {
			read[p] = len(owners) > 0
		} else if len(owners) == 0 {
			pl.lines = append(pl.lines, p+": no rule for this path, nothing runs for it")
		}
	}

	why := map[string]string{}
	for d, files := range changed {
		why[d] = "changed: " + files[0]
		if n := len(files) - 1; n > 0 {
			why[d] += fmt.Sprintf(" and %d more", n)
		}
	}
	if len(read) > 0 {
		names, err := namedPaths(pkgs)
		if err != nil {
			return plan{}, err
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

	policy := slices.ContainsFunc(paths, func(p string) bool {
		return slices.Contains(policyPackages, path.Dir(p)) || policyOnly(base, p) || policyOnly("HEAD", p)
	})
	goTest := func(args ...string) []string {
		return append([]string{"go", "test", "-count=1", "-timeout", "15m"}, args...)
	}
	only := func(d string, tests []string, args ...string) []string {
		return goTest(append(args, "-run", "^("+strings.Join(tests, "|")+")$", folder(d))...)
	}
	var whole, tagged []string
	var long [][]string
	for _, d := range sortedKeys(why) {
		pl.lines = append(pl.lines, d+": "+why[d])
		if policy && slices.Contains(policyPackages, d) {
			pl.lines = append(pl.lines, d+", policy tag: the change touches the policy build")
			tagged = append(tagged, folder(d))
		}
		p := pkgs[d]
		if !slices.Contains(longPackages, d) {
			if p.plain {
				whole = append(whole, folder(d))
			}
			continue
		}
		plain, err := testsIn(changed[d], func(f string) bool { return p.plainTests[f] })
		if err != nil {
			return plan{}, err
		}
		var policyTests []string
		if d == mashctl {
			if policyTests, err = testsIn(changed[d], func(f string) bool { return p.policyTests[f] && !p.plainTests[f] }); err != nil {
				return plan{}, err
			}
		}
		if len(plain) > 0 {
			pl.lines = append(pl.lines, d+", a long package: only "+strings.Join(plain, " ")+", of the changed test files")
			long = append(long, only(d, plain))
		}
		if len(policyTests) > 0 {
			pl.lines = append(pl.lines, d+", policy tag: only "+strings.Join(policyTests, " ")+", of the changed test files")
			long = append(long, only(d, policyTests, "-tags", "policy"))
		}
		if len(plain)+len(policyTests) == 0 {
			pl.lines = append(pl.lines, d+", a long package: no test in a changed test file, nothing runs there")
		}
	}
	if len(whole) > 0 {
		pl.commands = append(pl.commands, goTest(whole...))
	}
	pl.commands = append(pl.commands, long...)
	if len(tagged) > 0 {
		pl.commands = append(pl.commands, goTest(append([]string{"-tags", "policy"}, tagged...)...))
	}
	return pl, nil
}

// folder is the go command's argument for the package in folder d.
func folder(d string) string {
	if d == "." {
		return d
	}
	return "./" + d
}

// classify says which packages a changed path is part of, and whether tests may read it by name. Neither: no rule
// knows the path.
func classify(p string, pkgs map[string]*pkg) (owners []string, byName bool) {
	rootData := strings.HasPrefix(p, "testdata/") // of the package at the root
	inData := rootData || strings.Contains(p, "/testdata/")
	code := strings.HasSuffix(p, ".go") && !inData
	if code && pkgs[path.Dir(p)] != nil {
		return []string{path.Dir(p)}, false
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
	// Many tests write a go.mod of their own, so the name alone does not say that they read the module's.
	return owners, !code && p != "go.mod" && p != "go.sum"
}

// pkg is a package of the module, over the plain and the policy build.
type pkg struct {
	plain       bool // the plain build has it
	embeds      map[string]bool
	tests       map[string]bool // test files either build compiles
	plainTests  map[string]bool // test files the plain build compiles
	policyTests map[string]bool // test files the policy build compiles
}

// list returns the module's packages by folder ("." for the root), with -test for the files a test embeds.
func list() (map[string]*pkg, error) {
	mod, err := output("go", "list", "-m")
	if err != nil {
		return nil, err
	}
	module := strings.TrimSpace(string(mod))
	pkgs := map[string]*pkg{}
	for _, tags := range []string{"", "policy"} {
		out, err := output("go", "list", "-test", "-tags", tags, "-json=ImportPath,ForTest,Match,TestGoFiles,XTestGoFiles,EmbedFiles,TestEmbedFiles,XTestEmbedFiles", "./...")
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for {
			var l struct {
				ImportPath, ForTest                         string
				Match, TestGoFiles, XTestGoFiles            []string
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
			d, ok := ".", l.ImportPath == module
			if !ok {
				d, ok = strings.CutPrefix(l.ImportPath, module+"/")
			}
			if !ok {
				return nil, fmt.Errorf("go list: %s is outside %s", l.ImportPath, module)
			}
			p := pkgs[d]
			if p == nil {
				p = &pkg{embeds: map[string]bool{}, tests: map[string]bool{}, plainTests: map[string]bool{}, policyTests: map[string]bool{}}
				pkgs[d] = p
			}
			p.plain = p.plain || tags == ""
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
		c.BuildTags = tags
		c.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(src)), nil }
		ok, err := c.MatchFile(path.Dir(p), path.Base(p))
		return ok && err == nil
	}
	return compiled("policy") && !compiled()
}

// testsIn returns the tests, examples and fuzz targets that those of files define which compiled accepts: a deleted
// file, and one that is no test file, is none.
func testsIn(files []string, compiled func(string) bool) ([]string, error) {
	var names []string
	for _, f := range files {
		if !compiled(f) {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range file.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && testName.MatchString(fn.Name.Name) && fn.Name.Name != "TestMain" {
				names = append(names, fn.Name.Name)
			}
		}
	}
	sort.Strings(names)
	return names, nil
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
