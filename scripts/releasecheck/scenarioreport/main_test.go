package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testSource = `//go:build e2e

package p

import "testing"

func TestLit(t *testing.T) {
	t.Run("two words", func(t *testing.T) {})
}

func TestBuilt(t *testing.T) {
	for _, n := range []string{"a"} {
		t.Run(n, func(t *testing.T) {})
	}
}
`

const (
	goodPolicy   = "AT-001 ./scripts/policye2e TestPlain required\nAT-002 - - pending\n"
	goodScenario = "c/E2E-1 ./scripts/policye2e TestLit/two_words required\n" +
		"c/E2E-2 ./scripts/policye2e TestBuilt/a required\n" +
		"c/E2E-3 ./scripts/policye2e TestLit/gone required\n" +
		"c/E2E-4 ./scripts/policye2e TestGone required\n" +
		"c/E2E-5 ./scripts/policye2e TestLit waiting needs the VMs\n" +
		"c/E2E-6 - - waiting not written\n"
)

// write puts the files (slash paths under dir) in place.
func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// repo makes a git checkout with one commit holding the two lists and a test package, and returns it and its commit.
func repo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, map[string]string{
		policyList:                        goodPolicy,
		scenarioList:                      goodScenario,
		"scripts/policye2e/a_test.go":     testSource,
		"scripts/policye2e/plain_test.go": "package p\n\nimport \"testing\"\n\nfunc TestPlain(t *testing.T) {}\n",
	})
	for _, args := range [][]string{
		{"init", "-q"}, {"add", "scripts"},
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "--no-verify", "-m", "x"},
	} {
		if _, err := git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	commit, err := git(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return dir, commit
}

// Variables that select a repository (a git hook sets them) override -repo, so no git subprocess may inherit them. They
// point only at a checkout this test made.
func TestGitEnvironment(t *testing.T) {
	other, _ := repo(t)
	write(t, other, map[string]string{"scripts/other": "x\n"})
	for _, args := range [][]string{
		{"add", "scripts"},
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "--no-verify", "-m", "y"},
	} {
		if _, err := git(other, args...); err != nil {
			t.Fatal(err)
		}
	}
	head, err := git(other, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	dir, commit := repo(t)
	gitDir := filepath.Join(other, ".git")
	for name, value := range map[string]string{
		"GIT_DIR":              gitDir,
		"GIT_WORK_TREE":        other,
		"GIT_INDEX_FILE":       filepath.Join(gitDir, "index"),
		"GIT_COMMON_DIR":       gitDir,
		"GIT_OBJECT_DIRECTORY": filepath.Join(gitDir, "objects"),
	} {
		t.Setenv(name, value)
	}

	code, out, errOut := runReport("-repo", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.HasPrefix(out, "scenario report for commit "+commit+" ") || strings.Contains(out, "local changes") {
		t.Errorf("the report is not of -repo at %s:\n%s", commit, out)
	}

	fixture, made := repo(t)
	if _, err := os.Stat(filepath.Join(fixture, ".git")); err != nil {
		t.Errorf("the fixture has no repository of its own: %v", err)
	}
	after, err := git(other, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if after != head || made == head {
		t.Errorf("the fixture used the other checkout: its HEAD was %s, is %s; the fixture's is %s", head, after, made)
	}
}

func digests(names ...string) string {
	var b strings.Builder
	for _, n := range names {
		b.WriteString("binary sha256: " + strings.Repeat("a", 64) + "  " + n + "\n")
	}
	return b.String()
}

func runReport(args ...string) (int, string, string) {
	var out, errOut strings.Builder
	code := run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

const noTestTitle = "ids with no test (of the ids in the two lists; contract ids missing from them are not reported)"

// sectionOf is the body of one section of the report.
func sectionOf(out, title string) string {
	_, rest, _ := strings.Cut(out, "\n"+title+":\n")
	body, _, _ := strings.Cut(rest, "\n\n")
	return body
}

func TestFindings(t *testing.T) {
	dir, _ := repo(t)
	code, out, errOut := runReport("-repo", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, c := range []struct {
		section string
		want    []string
		not     []string
	}{
		{noTestTitle, []string{"policytests/AT-002", "c/E2E-6"}, []string{"c/E2E-5"}},
		{"named tests not in the source", []string{"TestLit/gone", "TestGone"}, []string{"two_words", "TestPlain", "TestBuilt"}},
		{"subtests that cannot be checked from source", []string{"TestBuilt/a"}, []string{"TestLit"}},
		{"ids with no receipt for the commit", []string{"policytests/AT-001", "c/E2E-1: none of its required tests (1)"}, []string{"c/E2E-5", "c/E2E-6"}},
		{"ids waiting", []string{"policytests/AT-002: no reason given", "c/E2E-5: needs the VMs", "c/E2E-6: not written"}, nil},
	} {
		got := sectionOf(out, c.section)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q is missing from\n%s", c.section, w, got)
			}
		}
		for _, n := range c.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: %q should not be in\n%s", c.section, n, got)
			}
		}
	}
}

// TestPlain has no build tag, so it is built under either list's tags; an e2e file is not built for policytests.txt.
func TestBuildTags(t *testing.T) {
	dir, _ := repo(t)
	write(t, dir, map[string]string{policyList: "AT-001 ./scripts/policye2e TestLit required\n"})
	_, out, _ := runReport("-repo", dir)
	if got := sectionOf(out, "named tests not in the source"); !strings.Contains(got, "policytests/AT-001") {
		t.Errorf("a test behind the e2e tag counted for policytests.txt:\n%s", got)
	}
}

func TestReceipts(t *testing.T) {
	dir, commit := repo(t)
	all := append([]string{"policye2e.test"}, e2eBinaries...)
	head := "# run\ncommit under test: " + commit + "\n"
	pass := "\nPASS: TestLit/two_words\n"
	for name, c := range map[string]struct {
		body   string
		counts bool
	}{
		"complete":           {head + digests(all...) + pass, true},
		"no digests":         {head + pass, false},
		"one binary missing": {head + digests(all[1:]...) + pass, false},
		"other commit":       {"commit under test: " + strings.Repeat("0", 40) + "\n" + digests(all...) + pass, false},
		"parent only":        {head + digests(all...) + "PASS: TestLit\n", false},
		"also failed":        {head + digests(all...) + pass + "FAIL: TestLit/two_words\n", false},
		"skipped":            {head + digests(all...) + pass + "SKIP: TestLit/two_words\n", false},
		"failed, space":      {head + digests(all...) + pass + "FAIL: TestLit/two_words \n", false},
		"skipped, tab, CRLF": {head + digests(all...) + pass + "SKIP: TestLit/two_words\t \r\n", false},
		"passed, space":      {head + digests(all...) + "PASS: TestLit/two_words \t\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			rd := t.TempDir()
			write(t, rd, map[string]string{"receipt.md": c.body, "test.log": "not a receipt"})
			code, out, errOut := runReport("-repo", dir, "-receipts", rd)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			if got := !strings.Contains(sectionOf(out, "ids with no receipt for the commit"), "c/E2E-1"); got != c.counts {
				t.Errorf("counts %v, want %v:\n%s", got, c.counts, out)
			}
		})
	}
}

// Each binary a receipt must name is needed on its own. The lists are written out here, not taken from the code.
func TestRequiredBinaries(t *testing.T) {
	for pkg, want := range map[string][]string{
		"./scripts/policye2e": {"policye2e.test", "mash", "mashctl", "mashctl-policy", "nats-server", "nats", "policymigrate"},
		"./internal/policy":   {"policy.test"},
	} {
		e := row{Pkg: pkg, Test: "TestPlain"}
		receiptOf := func(names []string) receipt {
			rc, err := parseReceipt("r.md", strings.NewReader("commit under test: c\n"+digests(names...)+"PASS: TestPlain\n"))
			if err != nil {
				t.Fatal(err)
			}
			return rc
		}
		if !counts(receiptOf(want), "c", e) {
			t.Errorf("%s: a receipt naming %v does not count", pkg, want)
		}
		for i, b := range want {
			if counts(receiptOf(slices.Concat(want[:i], want[i+1:])), "c", e) {
				t.Errorf("%s: a receipt without %s counts", pkg, b)
			}
		}
	}
}

// Lines inside a Markdown fence are command output: they give no commit, digest or PASS, but a FAIL, SKIP or PARTIAL RUN
// there still counts against the receipt.
func TestFencedOutput(t *testing.T) {
	dir, commit := repo(t)
	head := "commit under test: " + commit + "\n"
	all := digests(append([]string{"policye2e.test"}, e2eBinaries...)...)
	pass := "PASS: TestLit/two_words\n"
	fence := func(body string) string { return "```\n$ cmd\n" + body + "(exit 0)\n```\n" }
	for name, c := range map[string]struct {
		body   string
		counts bool
	}{
		"records around output": {head + all + fence("out\n") + pass, true},
		"other commit printed":  {head + all + fence("commit under test: "+strings.Repeat("0", 40)+"\n") + pass, true},
		"bad digest printed":    {head + all + fence("binary sha256: abc  mash\n") + pass, true},
		"PASS printed":          {head + all + fence(pass), false},
		"digests printed":       {head + fence(all) + pass, false},
		"after an info string":  {head + all + fence("```sh\n"+pass), false},
		"after a shorter fence": {head + all + "````\n```\n" + pass + "````\n", false},
		"after the other fence": {head + all + fence("~~~\n"+pass), false},
		"tilde fence":           {head + all + "~~~\n" + pass + "~~~\n", false},
		"CRLF":                  {head + all + strings.ReplaceAll(fence(pass), "\n", "\r\n"), false},
		"FAIL printed":          {head + all + pass + fence("FAIL: TestLit/two_words\n"), false},
		"SKIP printed":          {head + all + pass + fence("SKIP: TestLit\n"), false},
		"PARTIAL RUN printed":   {head + all + pass + fence("PARTIAL RUN: x\n"), false},
	} {
		t.Run(name, func(t *testing.T) {
			rd := t.TempDir()
			write(t, rd, map[string]string{"receipt.md": c.body})
			code, out, errOut := runReport("-repo", dir, "-receipts", rd)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			if got := !strings.Contains(sectionOf(out, "ids with no receipt for the commit"), "c/E2E-1:"); got != c.counts {
				t.Errorf("counts %v, want %v:\n%s", got, c.counts, out)
			}
		})
	}
}

// Only what go test runs is a test, and only a t.Run written directly in it is its child.
func TestSourceRules(t *testing.T) {
	dir, _ := repo(t)
	write(t, dir, map[string]string{
		"scripts/policye2e/rules_test.go": `package p

import "testing"

func TestMain(m *testing.M)             {}
func Testify(t *testing.T)              {}
func TestValue(t testing.T)             {}
func TestResult(t *testing.T) error     { return nil }
func TestGeneric[V any](t *testing.T)   {}
func Test_under(t *testing.T)           {}
func TestNest(t *testing.T) {
	t.Run("outer", func(t *testing.T) {
		t.Run("inner", func(t *testing.T) {})
	})
	t.Run("after", func(t *testing.T) {})
}
`,
		scenarioList: "c/E2E-1 ./scripts/policye2e TestMain required\n" +
			"c/E2E-2 ./scripts/policye2e Testify required\n" +
			"c/E2E-3 ./scripts/policye2e TestValue required\n" +
			"c/E2E-4 ./scripts/policye2e TestResult required\n" +
			"c/E2E-5 ./scripts/policye2e TestGeneric required\n" +
			"c/E2E-6 ./scripts/policye2e Test_under required\n" +
			"c/E2E-7 ./scripts/policye2e TestNest/inner required\n" +
			"c/E2E-8 ./scripts/policye2e TestNest/outer/inner required\n" +
			"c/E2E-9 ./scripts/policye2e TestNest/outer required\n" +
			"c/E2E-10 ./scripts/policye2e TestNest/after required\n",
	})
	code, out, errOut := runReport("-repo", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	gone := sectionOf(out, "named tests not in the source")
	unchecked := sectionOf(out, "subtests that cannot be checked from source")
	for id, want := range map[string]string{
		"c/E2E-1": "gone", "c/E2E-2": "gone", "c/E2E-3": "gone", "c/E2E-4": "gone", "c/E2E-5": "gone",
		"c/E2E-6": "found", "c/E2E-7": "unchecked", "c/E2E-8": "unchecked", "c/E2E-9": "found", "c/E2E-10": "found",
	} {
		got := "found"
		if strings.Contains(gone, id+"  ") {
			got = "gone"
		} else if strings.Contains(unchecked, id+"  ") {
			got = "unchecked"
		}
		if got != want {
			t.Errorf("%s is %s, want %s:\n%s", id, got, want, out)
		}
	}
}

// A receipt of a run filtered by E2E_RUN counts for no test, and the report says why it was ignored.
func TestPartialRunReceipt(t *testing.T) {
	dir, commit := repo(t)
	head := "commit under test: " + commit + "\n"
	all := digests(append([]string{"policye2e.test"}, e2eBinaries...)...)
	partial := "PARTIAL RUN: E2E_RUN=TestLit, not the full suite\n"
	for name, body := range map[string]string{
		"complete":   head + all + "PASS: TestLit/two_words\n" + partial,
		"no digests": head + "PASS: TestLit/two_words\n" + partial,
		"line first": partial + head + all + "PASS: TestLit/two_words\n",
		"CRLF":       head + all + "PASS: TestLit/two_words\n" + strings.ReplaceAll(partial, "\n", "\r\n"),
	} {
		t.Run(name, func(t *testing.T) {
			rd := t.TempDir()
			write(t, rd, map[string]string{"receipt.md": body})
			code, out, errOut := runReport("-repo", dir, "-receipts", rd)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			if got := sectionOf(out, "ids with no receipt for the commit"); !strings.Contains(got, "c/E2E-1:") {
				t.Errorf("a partial run counted:\n%s", out)
			}
			want := "receipt.md: does not count: it is a partial run"
			if got := sectionOf(out, "receipts"); !strings.Contains(got, want) {
				t.Errorf("%q is missing from\n%s", want, got)
			}
		})
	}
}

// A FAIL or SKIP line above or below a test, in the same go test tree, stops it counting.
func TestReceiptsTree(t *testing.T) {
	dir, commit := repo(t)
	write(t, dir, map[string]string{scenarioList: "c/E2E-1 ./scripts/policye2e TestLit required\n" +
		"c/E2E-2 ./scripts/policye2e TestLit/two_words required\n"})
	head := "commit under test: " + commit + "\n" + digests(append([]string{"policye2e.test"}, e2eBinaries...)...) +
		"PASS: TestLit\nPASS: TestLit/two_words\n"
	for name, c := range map[string]struct {
		line          string
		parent, child bool // whether the row counts
	}{
		"clean":                  {"", true, true},
		"parent failed":          {"FAIL: TestLit", false, false},
		"parent skipped":         {"SKIP: TestLit", false, false},
		"subtest failed":         {"FAIL: TestLit/two_words", false, false},
		"subtest skipped":        {"SKIP: TestLit/two_words", false, false},
		"other subtest failed":   {"FAIL: TestLit/other", false, true},
		"deeper subtest skipped": {"SKIP: TestLit/two_words/deeper", false, false},
		"a longer name failed":   {"FAIL: TestLitMore", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			rd := t.TempDir()
			write(t, rd, map[string]string{"receipt.md": head + c.line + "\n"})
			code, out, errOut := runReport("-repo", dir, "-receipts", rd)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			got := sectionOf(out, "ids with no receipt for the commit")
			for id, want := range map[string]bool{"c/E2E-1:": c.parent, "c/E2E-2:": c.child} {
				if counted := !strings.Contains(got, id); counted != want {
					t.Errorf("%s counts %v, want %v:\n%s", id, counted, want, out)
				}
			}
		})
	}
}

func TestOwnStepFailures(t *testing.T) {
	for name, c := range map[string]struct {
		files   map[string]string // written over the good checkout
		remove  string            // moved away from the checkout
		receipt map[string]string
		args    []string
		notRepo bool
		want    string
	}{
		"not a git checkout":      {notRepo: true, want: "git rev-parse"},
		"policy list missing":     {remove: policyList, want: "policytests.txt"},
		"scenario list missing":   {remove: scenarioList, want: "scenariotests.txt"},
		"policy list malformed":   {files: map[string]string{policyList: "AT-001 x\n"}, want: "line 1"},
		"policy list says wait":   {files: map[string]string{policyList: "AT-001 - - waiting why\n"}, want: "not required or pending"},
		"waiting with no reason":  {files: map[string]string{scenarioList: "c/E2E-1 - - waiting\n"}, want: "gives a reason"},
		"required with no test":   {files: map[string]string{scenarioList: "c/E2E-1 - - required\n"}, want: "names a package"},
		"id with no contract":     {files: map[string]string{scenarioList: "E2E-1 - - waiting why\n"}, want: "not an id"},
		"empty list":              {files: map[string]string{scenarioList: "# nothing\n"}, want: "lists no tests"},
		"package trailing slash":  {files: map[string]string{scenarioList: "c/E2E-1 ./scripts/policye2e/ TestLit required\n"}, want: "not a canonical package path"},
		"package double slash":    {files: map[string]string{scenarioList: "c/E2E-1 ./scripts//policye2e TestLit required\n"}, want: "not a canonical package path"},
		"package dot element":     {files: map[string]string{scenarioList: "c/E2E-1 ././scripts/policye2e TestLit required\n"}, want: "not a canonical package path"},
		"package without ./":      {files: map[string]string{scenarioList: "c/E2E-1 scripts/policye2e TestLit required\n"}, want: "not a canonical package path"},
		"package outside":         {files: map[string]string{policyList: "AT-001 ./../policye2e TestLit required\n"}, want: "not a canonical package path"},
		"source does not parse":   {files: map[string]string{"scripts/policye2e/bad_test.go": "package p\nfunc {\n"}, want: "sources of"},
		"receipts dir missing":    {args: []string{"-receipts", filepath.Join(t.TempDir(), "missing")}, want: "receipts"},
		"receipt with no commit":  {receipt: map[string]string{"r.md": "PASS: TestLit\n"}, want: "not a receipt"},
		"receipt with two":        {receipt: map[string]string{"r.md": "commit under test: a\ncommit under test: b\n"}, want: "two commits"},
		"receipt with bad digest": {receipt: map[string]string{"r.md": "commit under test: a\nbinary sha256: abc  mash\n"}, want: "malformed digest"},
		"receipt in open fence":   {receipt: map[string]string{"r.md": "commit under test: a\nPASS: TestLit\n```\nFAIL: TestLit\n"}, want: "r.md: ends inside a Markdown fence"},
		"fence hides the commit":  {receipt: map[string]string{"r.md": "```\ncommit under test: a\n"}, want: "r.md: ends inside a Markdown fence"},
		"output closes the fence": {receipt: map[string]string{"r.md": "commit under test: a\n```\n$ cmd\n```\nPASS: TestLit\n(exit 0)\n```\n"}, want: "r.md: ends inside a Markdown fence"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if c.notRepo {
				t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
			} else {
				dir, _ = repo(t)
			}
			write(t, dir, c.files)
			if c.remove != "" {
				if err := os.Rename(filepath.Join(dir, filepath.FromSlash(c.remove)), filepath.Join(t.TempDir(), "gone")); err != nil {
					t.Fatal(err)
				}
			}
			args := append([]string{"-repo", dir}, c.args...)
			if c.receipt != nil {
				rd := t.TempDir()
				write(t, rd, c.receipt)
				args = append(args, "-receipts", rd)
			}
			code, out, errOut := runReport(args...)
			if code != 1 || out != "" || !strings.Contains(errOut, c.want) {
				t.Errorf("exit %d, stdout %q, stderr %q; want exit 1 and %q", code, out, errOut, c.want)
			}
		})
	}
}

// The two real lists parse, name tests that are in the source, and name contracts that are in contracts/.
func TestRealLists(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	var out strings.Builder
	if err := report(&out, root, "none", ""); err != nil {
		t.Fatal(err)
	}
	if got := sectionOf(out.String(), "named tests not in the source"); strings.TrimSpace(got) != "none" {
		t.Errorf("named tests not in the source:\n%s", got)
	}
	f, err := os.Open(filepath.Join(root, filepath.FromSlash(scenarioList)))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := parseList(lists[1], f)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		// the harness writes a result line for top-level tests only
		if r.Pkg == e2ePackage && strings.Contains(r.Test, "/") {
			t.Errorf("%s: %s is a subtest, which no e2e receipt names", r.ID, r.Test)
		}
		contract, _, _ := strings.Cut(r.ID, "/")
		if _, err := os.Stat(filepath.Join(root, "contracts", contract+".md")); err != nil {
			t.Errorf("%s: %v", r.ID, err)
		}
	}
}
