package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type files map[string]string

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// commitFiles writes the files (an empty content deletes one) and commits.
func commitFiles(t *testing.T, dir string, change files) {
	t.Helper()
	for name, content := range change {
		p := filepath.Join(dir, name)
		if content == "" {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "c")
}

// clearGitEnv unsets every GIT_ variable for the rest of the test. A hook or a worktree sets GIT_DIR and others, which
// would point the test's git at a real repository, -C notwithstanding.
func clearGitEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "GIT_") {
			t.Setenv(name, "") // restores the value when the test ends
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// repo makes a repository with before on the branch main and change committed on a branch from it.
func repo(t *testing.T, before, change files) string {
	t.Helper()
	clearGitEnv(t)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	commitFiles(t, dir, before)
	gitIn(t, dir, "checkout", "-q", "-b", "pr")
	commitFiles(t, dir, change)
	return dir
}

func testlist(t *testing.T, dir, body string) (int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	env := func(name string) string {
		if name == "PR_BODY" {
			return body
		}
		return ""
	}
	code := run([]string{"--root", dir, "--base", "main", "--head", "pr"}, env, &out, &errOut)
	return code, out.String() + errOut.String()
}

// src is a test file of package p; decls are its functions.
func src(decls ...string) string {
	return "package p\n\nimport \"testing\"\n\n" + strings.Join(decls, "\n") + "\n"
}

func fn(name string, body ...string) string {
	return "func " + name + "(t *testing.T) {\n" + strings.Join(body, "\n") + "\n}\n"
}

func TestCompare(t *testing.T) {
	two := src(fn("TestA"), fn("TestB"))
	helper := "package p\n\nimport \"testing\"\n\nfunc need(tb testing.TB) { tb.Skip(\"no\") }\n"
	for _, c := range []struct {
		name           string
		before, change files
		body           string
		code           int
		want, not      []string
	}{
		{name: "nothing changed", before: files{"a/x_test.go": two}, change: files{}, code: 0,
			want: []string{"2 tests at the merge base, 2 at the head", "t.Run are not seen", "testlist: ok"}},
		{name: "removed", before: files{"a/x_test.go": two}, change: files{"a/x_test.go": src(fn("TestA"))}, code: 1,
			want: []string{"2 tests at the merge base, 1 at the head", "FAIL removed: a.TestB (was in a/x_test.go)", "Tests-Removed: a.TestB <reason>"}},
		{name: "whole file removed", before: files{"a/x_test.go": two}, change: files{"a/x_test.go": ""}, code: 1,
			want: []string{"a.TestA", "a.TestB"}},
		{name: "moved to another package", before: files{"a/x_test.go": two},
			change: files{"a/x_test.go": "", "b/y_test.go": two}, code: 0,
			want: []string{"moved: TestA: a -> b", "moved: TestB: a -> b"}},
		{name: "moved to another file", before: files{"a/x_test.go": two},
			change: files{"a/x_test.go": "", "a/y_test.go": two}, code: 0, not: []string{"\nmoved:", "FAIL"}},
		{name: "a copy that was already there hides nothing",
			before: files{"a/x_test.go": src(fn("TestA")), "b/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": ""}, code: 1, want: []string{"removed: a.TestA"}, not: []string{"\nmoved:"}},
		{name: "two gone, one new copy",
			before: files{"a/x_test.go": src(fn("TestA")), "b/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": "", "b/x_test.go": "", "c/x_test.go": src(fn("TestA"))}, code: 1,
			want: []string{"-> c", "FAIL removed:"}},
		{name: "one of two platform copies removed",
			before: files{"a/x_linux_test.go": src(fn("TestA")), "a/x_darwin_test.go": src(fn("TestA"))},
			change: files{"a/x_darwin_test.go": ""}, code: 1,
			want: []string{"2 tests at the merge base, 1 at the head", "removed: a.TestA (was in a/x_darwin_test.go)"}},
		{name: "renamed", before: files{"a/x_test.go": two}, change: files{"a/x_test.go": src(fn("TestA"), fn("TestC"))}, code: 1,
			want: []string{"removed: a.TestB"}},
		{name: "moved out of go test's sight", before: files{"a/x_test.go": two},
			change: files{"a/x_test.go": "", "a/testdata/x_test.go": two}, code: 1, want: []string{"removed: a.TestA"}},
		{name: "new skip", before: files{"a/x_test.go": two},
			change: files{"a/x_test.go": src(fn("TestA", `t.Skip("later")`), fn("TestB"))}, code: 1,
			want: []string{"FAIL now skips: a.TestA"}, not: []string{"TestB"}},
		{name: "new Skipf in a subtest and SkipNow in a benchmark",
			before: files{"a/x_test.go": src(fn("TestA"), "func BenchmarkA(b *testing.B) {}", "func FuzzA(f *testing.F) {}")},
			change: files{"a/x_test.go": src(
				fn("TestA", `t.Run("s", func(st *testing.T) { st.Skipf("%d", 1) })`),
				"func BenchmarkA(b *testing.B) { b.SkipNow() }", "func FuzzA(f *testing.F) { f.Skip() }")}, code: 1,
			want: []string{"now skips: a.TestA", "now skips: a.BenchmarkA", "now skips: a.FuzzA"}},
		{name: "new skip on a testing value held in a struct", before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": src("type world struct{ t *testing.T }",
				fn("TestA", "w := world{t}", `func() { w.t.Skip("root") }()`))}, code: 1,
			want: []string{"now skips: a.TestA"}},
		{name: "new skip through a helper in another file of the package",
			before: files{"a/x_test.go": two, "a/help.go": helper},
			change: files{"a/x_test.go": src(fn("TestA", "need(t)"), fn("TestB"))}, code: 1,
			want: []string{"now skips: a.TestA"}},
		{name: "a helper that starts to skip",
			before: files{"a/x_test.go": src(fn("TestA", "need(t)"), "func need(t *testing.T) {}")},
			change: files{"a/x_test.go": src(fn("TestA", "need(t)"), "func need(t *testing.T) { t.Skip() }")}, code: 1,
			want: []string{"now skips: a.TestA"}},
		{name: "two levels of helpers are not followed",
			before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": src(fn("TestA", "outer(t)"), "func outer(t *testing.T) { inner(t) }",
				"func inner(t *testing.T) { t.Skip() }")}, code: 0},
		{name: "a new test may skip", before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": src(fn("TestA"), fn("TestNew", "t.Skip()"))}, code: 0},
		{name: "a test that already skipped", before: files{"a/x_test.go": src(fn("TestA", "t.Skip()"))},
			change: files{"a/x_test.go": "", "b/x_test.go": src(fn("TestA", "t.Skip()"))}, code: 0},
		{name: "moved and now skips", before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": "", "b/x_test.go": src(fn("TestA", "t.Skip()"))}, code: 1,
			want: []string{"moved: TestA: a -> b", "now skips: a.TestA (in b/x_test.go)"}},
		{name: "build line added", before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": "//go:build policy\n\n" + src(fn("TestA"))}, code: 1,
			want: []string{"build constraint changed: a.TestA: no constraint in a/x_test.go, now [//go:build policy]"}},
		{name: "filename suffix added", before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": "", "a/x_darwin_test.go": src(fn("TestA"))}, code: 1,
			want: []string{"now [filename _darwin]"}},
		{name: "a suffix that is no constraint", before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": "", "a/linux_test.go": src(fn("TestA"))}, code: 0},
		{name: "a nested module is not the root module's",
			before: files{"go.mod": "module m\n", "a/x_test.go": two},
			change: files{"a/go.mod": "module n\n"}, code: 1,
			want: []string{"2 tests at the merge base, 0 at the head", "removed: a.TestA"}},
		{name: "a directory below a nested module",
			before: files{"go.mod": "module m\n", "n/go.mod": "module n\n", "n/a/x_test.go": two},
			change: files{}, code: 0, want: []string{"0 tests at the merge base, 0 at the head"}},
		{name: "new skip through a helper method",
			before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": src(fn("TestA", "w := world{t}", "w.require()")),
				"a/w_test.go": src("type world struct{ t *testing.T }", "func (w world) require() { w.t.Skip() }")}, code: 1,
			want: []string{"now skips: a.TestA"}},
		{name: "a call into an imported package is no method call",
			before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": "package p\n\nimport (\n\t\"testing\"\n\t\"example.com/nats.go\"\n\tother \"example.com/o\"\n)\n\n" +
				fn("TestA", "nats.Connect()", "other.Connect()"),
				"a/w_test.go": src("type world struct{ t *testing.T }", "func (w world) Connect() { w.t.Skip() }")}, code: 0},
		{name: "an example loses its output comment",
			before: files{"a/x_test.go": src("func ExampleA() {\n// Output: a\n}", "func ExampleB() {\n// Unordered output: b\n}", "func ExampleC() {\n// Output:\n}")},
			change: files{"a/x_test.go": src("func ExampleA() {}", "func ExampleB() {\n// Unordered output: b\n}", "func ExampleC() {\n// Output:\n}")}, code: 1,
			want: []string{"3 tests at the merge base, 2 at the head", "removed: a.ExampleA"}},
		{name: "a filename suffix before the first dot", before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": "", "a/x_windows.extra_test.go": src(fn("TestA"))}, code: 1,
			want: []string{"now [filename _windows]"}},
		{name: "tagged and platform files count",
			before: files{"a/p_test.go": "//go:build policy\n\n" + src(fn("TestP")), "a/x_darwin_test.go": src(fn("TestD"))},
			change: files{"a/p_test.go": "//go:build policy\n\n" + src(), "a/x_darwin_test.go": ""}, code: 1,
			want: []string{"2 tests at the merge base, 0 at the head", "a.TestP", "a.TestD"}},
		{name: "accepted line", before: files{"a/x_test.go": two}, change: files{"a/x_test.go": src(fn("TestA"))},
			body: "Words.\r\n\r\nTests-Removed: a.TestB covered by TestA now\r\nDecision: none\r\n", code: 0,
			want: []string{"==== ACCEPTED", "removed: a.TestB", "reason: covered by TestA now", "testlist: ok"}},
		{name: "one line accepts every kind for its name", before: files{"a/x_test.go": src(fn("TestA"))},
			change: files{"a/x_test.go": "//go:build linux\n\n" + src(fn("TestA", "t.Skip()"))},
			body:   "Tests-Removed: a.TestA needs a real server", code: 0,
			want: []string{"now skips: a.TestA", "build constraint changed: a.TestA"}},
		{name: "line without a reason", before: files{"a/x_test.go": two}, change: files{"a/x_test.go": src(fn("TestA"))},
			body: "Tests-Removed: a.TestB\nTests-Removed: a.TestB <reason>\nTests-Removed: a.TestB -", code: 1,
			want: []string{"NOT ACCEPTED, no reason given: Tests-Removed: a.TestB", "FAIL removed: a.TestB"}, not: []string{"==== ACCEPTED"}},
		{name: "a line for another name or in a comment", before: files{"a/x_test.go": two}, change: files{"a/x_test.go": src(fn("TestA"))},
			body: "Tests-Removed: b.TestB wrong package\n<!--\nTests-Removed: a.TestB hidden\n-->\n", code: 1,
			want: []string{"FAIL removed: a.TestB", "note: Tests-Removed: b.TestB matches nothing"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out := testlist(t, repo(t, c.before, c.change), c.body)
			if code != c.code {
				t.Errorf("exit %d, want %d\n%s", code, c.code, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q\n%s", w, out)
				}
			}
			for _, w := range c.not {
				if strings.Contains(out, w) {
					t.Errorf("output has %q\n%s", w, out)
				}
			}
		})
	}
}

// An inherited GIT_DIR must not make the tests write into the repository it names.
func TestInheritedGitDirUntouched(t *testing.T) {
	clearGitEnv(t)
	other := t.TempDir()
	gitIn(t, other, "init", "-q", "-b", "trunk")
	commitFiles(t, other, files{"other.txt": "x"})
	gitDir := filepath.Join(other, ".git")
	state := func() string {
		out, err := exec.Command("git", "--git-dir", gitDir, "log", "--all", "--format=%H %D").CombinedOutput()
		if err != nil {
			t.Fatalf("git log: %v %s", err, out)
		}
		return string(out)
	}
	want := state()
	t.Setenv("GIT_DIR", gitDir)
	repo(t, files{"a/x_test.go": src(fn("TestA"))}, files{})
	if got := state(); got != want {
		t.Errorf("the repository in GIT_DIR changed:\n%swas:\n%s", got, want)
	}
}

// What main gained or lost after the branch left it is not the pull request's.
func TestMergeBaseNotTheNewestBase(t *testing.T) {
	dir := repo(t, files{"a/x_test.go": src(fn("TestA"), fn("TestB"))}, files{"other.txt": "x"})
	gitIn(t, dir, "checkout", "-q", "main")
	commitFiles(t, dir, files{"a/y_test.go": src(fn("TestNewOnMain")), "a/x_test.go": src(fn("TestA"))})
	code, out := testlist(t, dir, "")
	if code != 0 || !strings.Contains(out, "2 tests at the merge base, 2 at the head") {
		t.Errorf("exit %d\n%s", code, out)
	}
}

func TestNames(t *testing.T) {
	dir := repo(t, files{"a/x_test.go": "package p\n\nimport (\n\t\"os\"\n\ttt \"testing\"\n)\n\n" +
		"func TestMain(m *tt.M) { os.Exit(m.Run()) }\n" +
		"func Test(t *tt.T) {}\nfunc Test_a(t *tt.T) {}\nfunc Test1(t *tt.T) {}\n" +
		"func Testify(t *tt.T) {}\nfunc Benchmark(b *tt.B) {}\nfunc FuzzX(f *tt.F) {}\n" +
		"func Example() {\n// Output: x\n}\nfunc ExampleT_method() {\n// Output:\n}\nfunc ExampleSilent() {}\nfunc Examples() {}\n" +
		"type s struct{}\n\nfunc (s) TestMethod(t *tt.T) {}\n",
		"a/y.go": "package p\n\nfunc TestNotInATestFile(x int) {}\n"}, files{})
	found, err := list(dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range found {
		names = append(names, f.name)
	}
	if got, want := strings.Join(names, " "), "Test Test_a Test1 Benchmark FuzzX Example ExampleT_method"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBodyFileAndUsage(t *testing.T) {
	dir := repo(t, files{"a/x_test.go": src(fn("TestA"))}, files{"a/x_test.go": ""})
	body := filepath.Join(t.TempDir(), "body")
	if err := os.WriteFile(body, []byte("Tests-Removed: a.TestA obsolete\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	none := func(string) string { return "" }
	var out bytes.Buffer
	if code := run([]string{"--root", dir, "--base", "main", "--head", "pr", "--body-file", body}, none, &out, &out); code != 0 {
		t.Errorf("exit %d\n%s", code, out.String())
	}
	for _, args := range [][]string{
		{"--root", dir},
		{"--root", dir, "--base", "no-such-branch"},
		{"--root", dir, "--base", "main", "--body-file", filepath.Join(dir, "none")},
	} {
		if code := run(args, none, &out, &out); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

// A test file that does not parse must fail the check, not count as empty.
func TestUnparsedFile(t *testing.T) {
	dir := repo(t, files{"a/x_test.go": src(fn("TestA"))}, files{"a/x_test.go": "package p\nfunc {"})
	if code, out := testlist(t, dir, ""); code != 2 || !strings.Contains(out, "a/x_test.go") {
		t.Errorf("exit %d\n%s", code, out)
	}
}
