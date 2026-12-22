// Command scenarioreport reports which contract scenarios have no test, no receipt or are waiting. It reads
// scripts/releasecheck/policytests.txt and scenariotests.txt. It judges policy-tag builds (what the policy and e2e
// tests build), not released mash. It knows only the ids in those two files: a contract id that is missing from them is
// not reported.
//
// Usage: go run ./scripts/releasecheck/scenarioreport [-repo DIR] [-receipts DIR]
//
// The commit is HEAD of -repo; the lists and the sources are read from its working tree. Findings are output, not
// failure: it exits 1 only when one of its own steps fails (an unreadable or malformed file, git, the receipts
// directory), and 2 on a usage error.
//
// Receipts are the *.md files of -receipts. A receipt counts for a test only when it has all of these lines, each at the
// start of a line:
//
//	commit under test: <the 40-hex commit>
//	binary sha256: <64 hex>  <binary name>     one line for every binary the run used
//	PASS: <test>                               the test as the list names it, subtests after a slash
//
// outside a Markdown fence (three or more backticks or tildes at the start of a line), and no "FAIL:" or "SKIP:" line
// for the test, for a test above it or for a subtest of it. A receipt with a "PARTIAL RUN:" line
// (scripts/policye2e/run.sh writes one when E2E_RUN filters the suite) counts for no test. Fenced lines are command
// output: their commit, digest and PASS lines are not read; FAIL, SKIP and PARTIAL RUN lines are read inside fences too.
// A receipt that ends inside a fence is malformed. Output that itself closes the fence around it is not detected when
// the fences still pair up.
// A filtered "-run TestX/sub" run also prints a passing TestX, and only the E2E_RUN of scripts/policye2e/run.sh is marked
// "PARTIAL RUN:", so a hand-made or unmarked filtered receipt is not detected.
// The binaries a receipt must name are the test binary of the row's package (<last element of the package>.test); for
// ./scripts/policye2e also mash, mashctl, mashctl-policy,
// nats-server, nats and policymigrate. The digests are not compared with any build: they record what ran.
//
// scripts/policye2e writes these result lines for top-level tests only, so its rows name those (a test passes only if
// its subtests do not fail). scripts/policye2e/run.sh also writes no binary digests today, so its receipts do not count.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	policyList   = "scripts/releasecheck/policytests.txt"
	scenarioList = "scripts/releasecheck/scenariotests.txt"
	e2ePackage   = "./scripts/policye2e"
)

var e2eBinaries = []string{"mash", "mashctl", "mashctl-policy", "nats-server", "nats", "policymigrate"}

// row is one test of one id. Test is "-" when the id has none; Waiting is the reason, "" for a required row.
type row struct {
	ID, Pkg, Test, Waiting string
	Tags                   []string // the build tags its test is built with
}

// list describes one of the two files.
type list struct {
	file, idPattern, waitingWord string
	needReason                   bool
	prefix                       string
	tags                         []string
}

var lists = []list{
	// pending is policytests.txt's word for waiting; its gate accepts no other.
	{file: policyList, idPattern: `^AT-[0-9]{3}$`, waitingWord: "pending", prefix: "policytests/", tags: []string{"race"}},
	{file: scenarioList, idPattern: `^[a-z0-9][a-z0-9.-]*/[A-Z0-9]+-[A-Z0-9]+$`, waitingWord: "waiting", needReason: true, tags: []string{"e2e"}},
}

func parseList(l list, r io.Reader) ([]row, error) {
	idRE := regexp.MustCompile(l.idPattern)
	var out []row
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		bad := func(format string, a ...any) error {
			return fmt.Errorf("%s line %d: %s", l.file, n, fmt.Sprintf(format, a...))
		}
		f := strings.Fields(line)
		if len(f) < 4 {
			return nil, bad("want <id> <package> <test> <required|%s>", l.waitingWord)
		}
		// one spelling per package: the binaries a receipt must name are chosen by it
		if rel, ok := strings.CutPrefix(f[1], "./"); f[1] != "-" && (!ok || !filepath.IsLocal(rel) || rel != path.Clean(rel)) {
			return nil, bad("%q is not a canonical package path (./dir/dir)", f[1])
		}
		if !idRE.MatchString(f[0]) {
			return nil, bad("%q is not an id of this file", f[0])
		}
		e := row{ID: l.prefix + f[0], Pkg: f[1], Test: f[2], Tags: l.tags}
		switch f[3] {
		case "required":
			if e.Pkg == "-" || e.Test == "-" {
				return nil, bad("a required row names a package and a test")
			}
		case l.waitingWord:
			e.Waiting = strings.Join(f[4:], " ")
			if e.Waiting == "" {
				if l.needReason {
					return nil, bad("a %s row gives a reason", l.waitingWord)
				}
				e.Waiting = "no reason given"
			}
		default:
			return nil, bad("status %q is not required or %s", f[3], l.waitingWord)
		}
		if (e.Pkg == "-") != (e.Test == "-") {
			return nil, bad("give both a package and a test, or - for both")
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", l.file, err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s lists no tests", l.file)
	}
	return out, nil
}

// testFuncs returns the top-level tests of the package directory that are built with tags, by name. A directory that
// does not exist has none.
func testFuncs(dir string, tags []string) (map[string]*ast.FuncDecl, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// the platform the gate and the e2e tests run on, whatever this report runs on
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.BuildTags = "linux", "amd64", true, tags
	out := map[string]*ast.FuncDecl{}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		ok, err := ctx.MatchFile(dir, e.Name())
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && isTest(fn) {
				out[fn.Name.Name] = fn
			}
		}
	}
	return out, nil
}

// isTest reports whether go test runs fn as a test: the name is Test, or Test and then anything but a lower-case
// letter, and it takes one *testing.T and returns nothing. So TestMain(m *testing.M) is not one.
func isTest(fn *ast.FuncDecl) bool {
	rest, ok := strings.CutPrefix(fn.Name.Name, "Test")
	if first, _ := utf8.DecodeRuneInString(rest); !ok || unicode.IsLower(first) {
		return false
	}
	t := fn.Type
	if fn.Recv != nil || t.TypeParams != nil || t.Results.NumFields() != 0 || t.Params.NumFields() != 1 {
		return false
	}
	ptr, ok := t.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := ptr.X.(type) {
	case *ast.Ident: // a dot import
		return x.Name == "T"
	case *ast.SelectorExpr:
		return x.Sel.Name == "T"
	}
	return false
}

// subtestName is a t.Run name as go test reports it.
func subtestName(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return '_'
		}
		return r
	}, s)
}

type found int

const (
	exists found = iota
	missing
	unknown // the source alone cannot say
)

// findSubtest looks for sub among the .Run(name, func) calls written in fn. Only a string literal can be compared: a
// name that is built at run time, a deeper level under a literal, or a call written inside another Run call (a subtest
// of that subtest) is unknown. A subtest made by a helper function is not seen.
func findSubtest(fn *ast.FuncDecl, sub string) found {
	res := missing
	var end token.Pos // the end of the function of the last outermost Run call
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Run" {
			return true
		}
		nested := call.Pos() < end
		if !nested {
			end = call.Args[1].End()
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			if res == missing {
				res = unknown
			}
			return true
		}
		name, err := strconv.Unquote(lit.Value)
		switch {
		case err != nil:
		case subtestName(name) == sub && !nested:
			res = exists
		case subtestName(name) == sub && res == missing:
			res = unknown
		case strings.HasPrefix(sub, subtestName(name)+"/") && res == missing:
			res = unknown
		}
		return true
	})
	return res
}

// receipt is what one receipt file says.
type receipt struct {
	name, commit   string
	binaries       map[string]bool
	passed, failed map[string]bool // failed holds FAIL and SKIP lines
	partial        bool            // the run was filtered
}

var (
	commitRE = regexp.MustCompile(`^commit under test: (\S+)$`)
	digestRE = regexp.MustCompile(`^binary sha256: [0-9a-f]{64}  (\S+)$`)
	resultRE = regexp.MustCompile(`^(PASS|FAIL|SKIP): (\S+)$`)
	fenceRE  = regexp.MustCompile("^(`{3,}|~{3,})")
)

func parseReceipt(name string, r io.Reader) (receipt, error) {
	rc := receipt{name: name, binaries: map[string]bool{}, passed: map[string]bool{}, failed: map[string]bool{}}
	br := bufio.NewReader(r) // command output in a receipt can have lines of any length
	fence := ""              // the run of ` or ~ that opened the fence the line is in
	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return rc, err
		}
		s := strings.TrimRight(line, "\r\n")
		fenced := fence != ""
		if m := fenceRE.FindString(s); !fenced {
			fence = m
		} else if strings.HasPrefix(m, fence) && strings.TrimRight(s, " \t") == m {
			fence = ""
		}
		if m := commitRE.FindStringSubmatch(s); m != nil && !fenced {
			if rc.commit != "" && rc.commit != m[1] {
				return rc, errors.New("names two commits")
			}
			rc.commit = m[1]
		} else if m := digestRE.FindStringSubmatch(s); m != nil && !fenced {
			rc.binaries[m[1]] = true
		} else if strings.HasPrefix(s, "binary sha256:") && !fenced {
			return rc, fmt.Errorf("malformed digest line %q", s)
		} else if strings.HasPrefix(s, "PARTIAL RUN:") {
			rc.partial = true
		} else if m := resultRE.FindStringSubmatch(strings.TrimRight(s, " \t")); m != nil {
			if m[1] != "PASS" {
				rc.failed[m[2]] = true
			} else if !fenced {
				rc.passed[m[2]] = true
			}
		}
		if err == io.EOF {
			break
		}
	}
	if fence != "" { // the fences do not pair up, so what was read as outside them cannot be trusted
		return rc, errors.New("ends inside a Markdown fence")
	}
	if rc.commit == "" {
		return rc, errors.New(`no "commit under test:" line, so not a receipt`)
	}
	return rc, nil
}

func loadReceipts(dir string) ([]receipt, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("receipts: %w", err)
	}
	var out []receipt
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("receipts: %w", err)
		}
		rc, err := parseReceipt(e.Name(), f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("receipts: %s: %w", e.Name(), err)
		}
		out = append(out, rc)
	}
	return out, nil
}

func needed(pkg string) []string {
	n := []string{path.Base(pkg) + ".test"}
	if pkg == e2ePackage {
		n = append(n, e2eBinaries...)
	}
	return n
}

func counts(rc receipt, commit string, e row) bool {
	if rc.commit != commit || rc.partial || !rc.passed[e.Test] {
		return false
	}
	for name := range rc.failed { // the test itself, a test above it or a subtest of it
		if strings.HasPrefix(e.Test+"/", name+"/") || strings.HasPrefix(name, e.Test+"/") {
			return false
		}
	}
	return !slices.ContainsFunc(needed(e.Pkg), func(b string) bool { return !rc.binaries[b] })
}

func section(w io.Writer, title string, lines []string) {
	fmt.Fprintf(w, "\n%s:\n", title)
	if len(lines) == 0 {
		lines = []string{"none"}
	}
	for _, l := range lines {
		fmt.Fprintf(w, "  %s\n", l)
	}
}

// report reads the lists under repo and the receipts, and writes the findings. An error is a failed step.
func report(w io.Writer, repo, commit, receiptDir string) error {
	var rows []row
	for _, l := range lists {
		f, err := os.Open(filepath.Join(repo, filepath.FromSlash(l.file)))
		if err != nil {
			return err
		}
		r, err := parseList(l, f)
		f.Close()
		if err != nil {
			return err
		}
		rows = append(rows, r...)
	}
	var receipts []receipt
	if receiptDir != "" {
		var err error
		if receipts, err = loadReceipts(receiptDir); err != nil {
			return err
		}
	}

	var ids, noTest, gone, unchecked, noReceipt, waiting []string
	byID := map[string][]row{}
	for _, e := range rows {
		if _, ok := byID[e.ID]; !ok {
			ids = append(ids, e.ID)
		}
		byID[e.ID] = append(byID[e.ID], e)
	}
	funcs := map[string]map[string]*ast.FuncDecl{}
	for _, id := range ids {
		var tests, required int
		var lacking, reasons []string
		for _, e := range byID[id] {
			if e.Waiting != "" && !slices.Contains(reasons, e.Waiting) {
				reasons = append(reasons, e.Waiting)
			}
			if e.Test == "-" {
				continue
			}
			tests++
			key := e.Pkg + " " + strings.Join(e.Tags, ",")
			if _, ok := funcs[key]; !ok {
				fns, err := testFuncs(filepath.Join(repo, filepath.FromSlash(e.Pkg)), e.Tags)
				if err != nil {
					return fmt.Errorf("sources of %s: %w", e.Pkg, err)
				}
				funcs[key] = fns
			}
			top, sub, isSub := strings.Cut(e.Test, "/")
			what := id + "  " + e.Pkg + " " + e.Test
			if fn := funcs[key][top]; fn == nil {
				gone = append(gone, what+": no func "+top+" in the files built with "+strings.Join(e.Tags, ","))
			} else if isSub {
				switch findSubtest(fn, sub) {
				case missing:
					gone = append(gone, what+": no t.Run of this name is written in "+top)
				case unknown:
					unchecked = append(unchecked, what+": "+top+" exists; it builds subtest names at run time or nests them")
				}
			}
			if e.Waiting == "" {
				required++
				if !slices.ContainsFunc(receipts, func(rc receipt) bool { return counts(rc, commit, e) }) {
					lacking = append(lacking, e.Test)
				}
			}
		}
		if tests == 0 {
			noTest = append(noTest, id)
		}
		if len(reasons) > 0 {
			waiting = append(waiting, id+": "+strings.Join(reasons, "; "))
		}
		switch {
		case len(lacking) == 0:
		case len(lacking) == required:
			noReceipt = append(noReceipt, fmt.Sprintf("%s: none of its required tests (%d)", id, required))
		default:
			noReceipt = append(noReceipt, fmt.Sprintf("%s: %d of %d required tests: %s", id, len(lacking), required, strings.Join(lacking, ", ")))
		}
	}

	var notes []string
	if receiptDir == "" {
		notes = []string{"no -receipts directory given"}
	}
	for _, rc := range receipts {
		switch {
		case rc.commit != commit:
			notes = append(notes, rc.name+": does not count: it is for commit "+rc.commit)
		case rc.partial:
			notes = append(notes, rc.name+": does not count: it is a partial run")
		case len(rc.binaries) == 0:
			notes = append(notes, rc.name+": does not count: it names no binary digests")
		default:
			notes = append(notes, rc.name+": names this commit and digests of "+strings.Join(slices.Sorted(maps.Keys(rc.binaries)), ", "))
		}
	}

	fmt.Fprintf(w, "scenario report for commit %s (policy-tag builds, not released mash): %d ids\n", commit, len(ids))
	section(w, "receipts", notes)
	section(w, "ids with no test (of the ids in the two lists; contract ids missing from them are not reported)", noTest)
	section(w, "named tests not in the source", gone)
	section(w, "subtests that cannot be checked from source", unchecked)
	section(w, "ids with no receipt for the commit", noReceipt)
	section(w, "ids waiting", waiting)
	return nil
}

// repoVars select or redirect a repository (git rev-parse --local-env-vars, and GIT_NAMESPACE). A git hook sets some of
// them, and they override -C.
var repoVars = []string{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
	"GIT_DIR", "GIT_GRAFT_FILE", "GIT_IMPLICIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_NAMESPACE", "GIT_NO_REPLACE_OBJECTS",
	"GIT_OBJECT_DIRECTORY", "GIT_PREFIX", "GIT_REPLACE_REF_BASE", "GIT_SHALLOW_FILE", "GIT_WORK_TREE",
}

// git runs git in repo, and in no other repository that the environment names.
func git(repo string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(repoVars, name)
	})
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("scenarioreport", flag.ContinueOnError)
	fl.SetOutput(stderr)
	repo := fl.String("repo", ".", "the checkout to report on")
	receipts := fl.String("receipts", "", "a directory of receipt *.md files")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() > 0 {
		fmt.Fprintf(stderr, "scenarioreport: unexpected argument %q\n", fl.Arg(0))
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "scenarioreport: %v\n", err)
		return 1
	}
	commit, err := git(*repo, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return fail(err)
	}
	changes, err := git(*repo, "status", "--porcelain")
	if err != nil {
		return fail(err)
	}
	var out strings.Builder // nothing is printed for a report that could not be finished
	if err := report(&out, *repo, commit, *receipts); err != nil {
		return fail(err)
	}
	if changes != "" {
		fmt.Fprintln(&out, "\nnote: the working tree has local changes; the lists and sources read are not exactly the commit.")
	}
	if _, err := io.WriteString(stdout, out.String()); err != nil {
		return fail(err)
	}
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }
