package main

import (
	"bytes"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// module is a small repository with one of each thing the rule looks at: packages that import a changed one, long packages,
// files only the policy build compiles, and tests that name paths in each of the ways the tests of this repository do.
var module = map[string]string{
	"go.mod": "module example.com/m\n\ngo 1.27\n",

	"internal/low/low.go":               "package low\n\nconst X = 1\n",
	"internal/low/low_test.go":          "package low\n\nimport \"testing\"\n\nfunc TestLow(t *testing.T) {\n\tif X != 1 {\n\t\tt.Fatal(X)\n\t}\n}\n",
	"internal/low/testdata/a.golden":    "a\n",
	"mash.go":                           "package mash\n",
	"mash_test.go":                      "package mash\n\nimport \"testing\"\n\nfunc TestRoot(t *testing.T) {}\n",
	"cmd/mash/main_test.go":             "package main\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) { m.Run() }\nfunc TestMash(t *testing.T) {}\nfunc ExampleMash() {}\nfunc FuzzMash(f *testing.F) { f.Skip() }\nfunc Testify() {}\nfunc helper() {}\n",
	"scripts/releasecheck/main.go":      "package main\n\nfunc main() {}\n",
	"scripts/releasecheck/main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestRelease(t *testing.T) {}\n",
	"internal/names/github_test.go":     "package names\n\nconst g, h = \"../../.github/named.yml\", \"go.mod\"\n",
	".github/named.yml":                 "n: 1\n",
	"internal/mid/mid.go":               "package mid\n\nimport _ \"example.com/m/internal/low\"\n",
	"internal/top/top.go":               "package top\n\nimport _ \"example.com/m/internal/mid\"\n",
	"internal/bytest/bytest.go":         "package bytest\n",
	"internal/bytest/bytest_test.go":    "package bytest_test\n\nimport _ \"example.com/m/internal/mid\"\n",
	"internal/usestest/usestest.go":     "package usestest\n\nimport _ \"example.com/m/internal/bytest\"\n",
	"internal/tagged/tagged.go":         "package tagged\n",
	"internal/alone/alone.go":           "package alone\n",
	"internal/leaf/leaf.go":             "package leaf\n",
	"internal/dot.test/dot.go":          "package dot\n\nimport _ \"example.com/m/internal/leaf\"\n",
	"internal/features/features.go":     "package features\n",
	"internal/policycheck/check.go":     "package policycheck\n\nimport _ \"example.com/m/internal/features\"\n",
	"internal/embeds/embeds.go":         "package embeds\n\nimport _ \"embed\"\n\n//go:embed words.md\nvar Words string\n",
	"internal/embeds/words.md":          "words\n",
	"internal/names/names.go":           "package names\n",
	"internal/names/literal_test.go":    "package names\n\nconst a = \"../../docs/named.md\"\n",
	"internal/names/joined_test.go":     "package names\n\nimport \"path/filepath\"\n\nvar b = filepath.Join(\"..\", \"..\", \"contracts\", \"joined.md\")\n",
	"internal/names/glob_test.go":       "package names\n\nconst c = \"docs/reference/mash*\"\n",
	"internal/names/prose_test.go":      "package names\n\nconst d = \"no docs or plugin here, see docs/prose.md.\"\n",
	"internal/names/sh_test.go":         "package names\n\nconst e = \"bash scripts/skills_test.sh\"\n",
	"internal/names/excluded_test.go":   "//go:build e2e\n\npackage names\n\nconst f = \"docs/e2e-only.md\"\n",
	"internal/specdir/specdir.go":       "package specdir\n",
	"internal/specdir/specdir_test.go":  "package specdir\n\nimport \"path/filepath\"\n\nfunc spec(f string) string { return filepath.Join(\"..\", \"..\", \"spec\", f) }\n",
	"scripts/tool/main.go":              "package main\n\nfunc main() {}\n",
	"scripts/tool/main_test.go":         "package main\n\nconst words = \"words.txt\"\n",
	"scripts/tool/words.txt":            "w\n",
	"scripts/embedtest/main.go":         "package main\n\nfunc main() {}\n",
	"scripts/embedtest/main_test.go":    "package main\n\nimport _ \"embed\"\n\n//go:embed only.txt\nvar only string\n",
	"scripts/embedtest/only.txt":        "o\n",
	"scripts/built/main.go":             "package main\n\nfunc main() {}\n",
	"scripts/built/main_test.go":        "package main\n",
	"internal/builds/builds.go":         "package builds\n",
	"internal/builds/builds_test.go":    "package builds\n\nimport \"path/filepath\"\n\nfunc cmd(root string) string { return filepath.Join(root, \"scripts\", \"built\") }\n",
	"scripts/skills_test.sh":            "cat \"$root/skills/setup/SKILL.md\" \"${root}/plugin/hooks.json\"\n",
	"scripts/unnamed.sh":                "true\n",
	"skills/setup/SKILL.md":             "s\n",
	"plugin/hooks.json":                 "{}\n",
	"plugin/other.json":                 "{}\n",
	"spec/mash.json":                    "{}\n",
	"docs/named.md":                     "n\n",
	"docs/prose.md":                     "p\n",
	"docs/e2e-only.md":                  "e\n",
	"docs/reference/mash-send.md":       "m\n",
	"docs/unnamed.md":                   "u\n",
	"docs/evidence/run/main.txt":        "e\n",
	"contracts/joined.md":               "j\n",
	"changelog.d/1.fixed.md":            "f\n",
	"ci/signers":                        "s\n",
	".claude-plugin/marketplace.json":   "{}\n",
	"NOTES.md":                          "n\n",
	"LICENSE":                           "l\n",
	".github/workflows/ci.yml":          "on: push\n",
	"scripts/ci-test-changed/main.go":   "package main\n\nfunc main() {}\n",
	"cmd/mash/main.go":                  "package main\n\nimport _ \"example.com/m/internal/alone\"\n\nfunc main() {}\n",
	"cmd/mashctl/main.go":               "package main\n\nimport _ \"example.com/m/internal/policycheck\"\n\nfunc main() {}\n",
	"cmd/mashctl/endpoint_test.go":      "package main\n\nimport \"testing\"\n\nfunc TestEndpointAdd(t *testing.T) {}\nfunc TestQuick(t *testing.T) {}\nfunc TestConformance(t *testing.T) {}\n",
	"cmd/mashctl/strict_test.go":        "package main\n\nimport \"testing\"\n\nfunc TestStrictSpec(t *testing.T) {}\n",
	"cmd/mashctl/policy.go":             "//go:build policy\n\npackage main\n\nimport _ \"example.com/m/internal/tagged\"\n",
	"cmd/mashctl/policy_unix.go":        "//go:build policy && !windows\n\npackage main\n",
	"cmd/mashctl/policy_test.go":        "//go:build policy\n\npackage main\n\nimport \"testing\"\n\nfunc TestEndpointPolicy(t *testing.T) {}\nfunc TestPolicyQuick(t *testing.T) {}\n",
	"cmd/mashctl/policy_off.go":         "//go:build !policy\n\npackage main\n",
	"cmd/mashctl/unix.go":               "//go:build unix\n\npackage main\n",
	"cmd/mashctl/testdata/list.golden":  "l\n",
	"scripts/e2e/e2e_test.go":           "//go:build e2e\n\npackage e2e\n",
	"internal/low/README.md":            "r\n",
	"internal/orphan/testdata/x.golden": "x\n",
	"internal/endpoint/endpoint.go":     "package endpoint\n",
	"internal/endpoint/a_test.go":       "package endpoint\n\nimport \"testing\"\n\nfunc TestEndpointA(t *testing.T) {}\nfunc TestStrictB(t *testing.T) {}\nfunc TestC(t *testing.T) {}\nfunc TestD(t *testing.T) {}\n",
}

const (
	plainCmd = "go test -count=1 -timeout 15m "
	tagCmd   = "go test -count=1 -timeout 15m -tags policy "
	noTest   = ", a long package: no test in a changed test file, nothing runs there"
)

func gitIn(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// change makes the repository, commits files over it (an empty content deletes the file), moves into it and returns the
// base revision.
func change(t *testing.T, files map[string]string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Chdir(t.TempDir())
	gitIn(t, "init", "-q")
	write := func(files map[string]string) {
		for f, body := range files {
			if body == "" {
				if err := os.Remove(f); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		gitIn(t, "add", "-A")
		gitIn(t, "commit", "-q", "--allow-empty", "-m", "c")
	}
	write(module)
	base := gitIn(t, "rev-parse", "HEAD")
	write(files)
	return base
}

// touch returns a change that adds a line to each file.
func touch(files ...string) map[string]string {
	m := map[string]string{}
	for _, f := range files {
		nl := "\n"
		if strings.HasSuffix(f, ".go") {
			nl = "\n// touched\n"
		}
		m[f] = module[f] + nl
	}
	return m
}

func TestChoose(t *testing.T) {
	merge := func(ms ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range ms {
			maps.Copy(out, m)
		}
		return out
	}
	// noRule is all that is printed for a path no rule knows.
	noRule := func(p string) []string {
		return []string{p + ": no rule for this path, nothing runs for it", "no test to run"}
	}
	for _, c := range []struct {
		name  string
		files map[string]string
		lines []string // all that is printed, in order, the commands after "+ "
	}{
		{"go.mod", touch("go.mod"), noRule("go.mod")},
		{"go.sum", map[string]string{"go.sum": "\n"}, noRule("go.sum")},
		{"a workflow no test names beside a package", touch(".github/workflows/ci.yml", "internal/alone/alone.go"), []string{
			".github/workflows/ci.yml: no test names it",
			"internal/alone: changed: internal/alone/alone.go",
			"+ " + plainCmd + "./internal/alone",
		}},
		{"a file under .github a test names", touch(".github/named.yml"), []string{
			"internal/names: its tests name .github/named.yml", "+ " + plainCmd + "./internal/names",
		}},
		{"this command", touch("scripts/ci-test-changed/main.go"), []string{
			"scripts/ci-test-changed: changed: scripts/ci-test-changed/main.go", "+ " + plainCmd + "./scripts/ci-test-changed",
		}},
		{"a file no test names", touch("LICENSE", "docs/named.md"), []string{
			"LICENSE: no test names it",
			"internal/names: its tests name docs/named.md",
			"+ " + plainCmd + "./internal/names",
		}},
		{"a new top-level folder", map[string]string{"tools/x.json": "{}\n"}, []string{"tools/x.json: no test names it", "no test to run"}},
		{"a package that is gone", map[string]string{"internal/top/top.go": ""}, noRule("internal/top/top.go")},
		{"a Go file neither build compiles", touch("scripts/e2e/e2e_test.go"), noRule("scripts/e2e/e2e_test.go")},
		{"a data file of no package", touch("internal/orphan/testdata/x.golden"), []string{"internal/orphan/testdata/x.golden: no test names it", "no test to run"}},
		{"nothing", nil, []string{"no test to run"}},
		{"a file name with a newline and a quote", map[string]string{"docs/a\n\"b\".md": "x\n"}, []string{
			"docs/a\n\"b\".md: no test names it", "no test to run",
		}},

		{"a package and not those that import it", touch("internal/low/low.go"), []string{
			"internal/low: changed: internal/low/low.go",
			"+ " + plainCmd + "./internal/low",
		}},
		{"two files of a package, one of them a test", touch("internal/low/low.go", "internal/low/low_test.go", "internal/top/top.go"), []string{
			"internal/low: changed: internal/low/low.go and 1 more",
			"internal/top: changed: internal/top/top.go",
			"+ " + plainCmd + "./internal/low ./internal/top",
		}},
		{"a package in a folder named like a test binary", touch("internal/dot.test/dot.go"), []string{
			"internal/dot.test: changed: internal/dot.test/dot.go",
			"+ " + plainCmd + "./internal/dot.test",
		}},
		{"a data file of a package", touch("internal/low/testdata/a.golden"), []string{
			"internal/low: changed: internal/low/testdata/a.golden",
			"+ " + plainCmd + "./internal/low",
		}},
		{"an embedded file", touch("internal/embeds/words.md"), []string{
			"internal/embeds: changed: internal/embeds/words.md",
			"+ " + plainCmd + "./internal/embeds",
		}},
		{"a file only a test embeds", touch("scripts/embedtest/only.txt"), []string{
			"scripts/embedtest: changed: scripts/embedtest/only.txt",
			"+ " + plainCmd + "./scripts/embedtest",
		}},
		{"a command the tests of another package build", touch("scripts/built/main.go"), []string{
			"scripts/built: changed: scripts/built/main.go",
			"+ " + plainCmd + "./scripts/built",
		}},

		{"the long packages with no changed test", touch("mash.go", "cmd/mash/main.go", "cmd/mashctl/main.go", "internal/endpoint/endpoint.go", "scripts/releasecheck/main.go"), []string{
			".: changed: mash.go",
			"." + noTest,
			"cmd/mash: changed: cmd/mash/main.go",
			"cmd/mash" + noTest,
			"cmd/mashctl: changed: cmd/mashctl/main.go",
			"cmd/mashctl" + noTest,
			"internal/endpoint: changed: internal/endpoint/endpoint.go",
			"internal/endpoint" + noTest,
			"scripts/releasecheck: changed: scripts/releasecheck/main.go",
			"scripts/releasecheck" + noTest,
			"no test to run",
		}},
		{"the long packages with changed tests", touch("mash_test.go", "cmd/mash/main_test.go", "internal/endpoint/a_test.go", "scripts/releasecheck/main_test.go", "internal/alone/alone.go"), []string{
			".: changed: mash_test.go",
			"., a long package: only TestRoot, of the changed test files",
			"cmd/mash: changed: cmd/mash/main_test.go",
			"cmd/mash, a long package: only ExampleMash FuzzMash TestMash, of the changed test files",
			"internal/alone: changed: internal/alone/alone.go",
			"internal/endpoint: changed: internal/endpoint/a_test.go",
			"internal/endpoint, a long package: only TestC TestD TestEndpointA TestStrictB, of the changed test files",
			"scripts/releasecheck: changed: scripts/releasecheck/main_test.go",
			"scripts/releasecheck, a long package: only TestRelease, of the changed test files",
			"+ " + plainCmd + "./internal/alone",
			"+ " + plainCmd + "-run ^(TestRoot)$ .",
			"+ " + plainCmd + "-run ^(ExampleMash|FuzzMash|TestMash)$ ./cmd/mash",
			"+ " + plainCmd + "-run ^(TestC|TestD|TestEndpointA|TestStrictB)$ ./internal/endpoint",
			"+ " + plainCmd + "-run ^(TestRelease)$ ./scripts/releasecheck",
		}},
		{"a changed test file of mashctl", touch("cmd/mashctl/endpoint_test.go"), []string{
			"cmd/mashctl: changed: cmd/mashctl/endpoint_test.go",
			"cmd/mashctl, a long package: only TestConformance TestEndpointAdd TestQuick, of the changed test files",
			"+ " + plainCmd + "-run ^(TestConformance|TestEndpointAdd|TestQuick)$ ./cmd/mashctl",
		}},
		{"a deleted test file", map[string]string{"cmd/mashctl/endpoint_test.go": ""}, []string{
			"cmd/mashctl: changed: cmd/mashctl/endpoint_test.go",
			"cmd/mashctl" + noTest,
			"no test to run",
		}},
		{"a data file of mashctl", touch("cmd/mashctl/testdata/list.golden"), []string{
			"cmd/mashctl: changed: cmd/mashctl/testdata/list.golden",
			"cmd/mashctl" + noTest,
			"no test to run",
		}},

		{"a policy-tagged file", touch("cmd/mashctl/policy.go"), []string{
			"cmd/mashctl: changed: cmd/mashctl/policy.go",
			"cmd/mashctl" + noTest,
			"no test to run",
		}},
		{"a test file both builds compile beside a policy-tagged file", touch("cmd/mashctl/policy.go", "cmd/mashctl/endpoint_test.go"), []string{
			"cmd/mashctl: changed: cmd/mashctl/endpoint_test.go and 1 more",
			"cmd/mashctl, a long package: only TestConformance TestEndpointAdd TestQuick, of the changed test files",
			"+ " + plainCmd + "-run ^(TestConformance|TestEndpointAdd|TestQuick)$ ./cmd/mashctl",
		}},
		{"a policy-tagged test file", touch("cmd/mashctl/policy_test.go"), []string{
			"cmd/mashctl: changed: cmd/mashctl/policy_test.go",
			"cmd/mashctl, policy tag: only TestEndpointPolicy TestPolicyQuick, of the changed test files",
			"+ " + tagCmd + "-run ^(TestEndpointPolicy|TestPolicyQuick)$ ./cmd/mashctl",
		}},
		{"internal/features", touch("internal/features/features.go"), []string{
			"internal/features: changed: internal/features/features.go",
			"internal/features, policy tag: the change touches the policy build",
			"+ " + plainCmd + "./internal/features",
			"+ " + tagCmd + "./internal/features",
		}},
		{"internal/policycheck", touch("internal/policycheck/check.go"), []string{
			"internal/policycheck: changed: internal/policycheck/check.go",
			"internal/policycheck, policy tag: the change touches the policy build",
			"+ " + plainCmd + "./internal/policycheck",
			"+ " + tagCmd + "./internal/policycheck",
		}},

		{"a path in a literal", touch("docs/named.md"), []string{
			"internal/names: its tests name docs/named.md", "+ " + plainCmd + "./internal/names",
		}},
		{"a path in the middle of a literal", touch("docs/prose.md"), []string{
			"internal/names: its tests name docs/prose.md", "+ " + plainCmd + "./internal/names",
		}},
		{"a joined path", touch("contracts/joined.md"), []string{
			"internal/names: its tests name contracts/joined.md", "+ " + plainCmd + "./internal/names",
		}},
		{"a pattern", touch("docs/reference/mash-send.md"), []string{
			"internal/names: its tests name docs/reference/mash-send.md", "+ " + plainCmd + "./internal/names",
		}},
		{"a folder", touch("spec/mash.json"), []string{
			"internal/specdir: its tests name spec/mash.json", "+ " + plainCmd + "./internal/specdir",
		}},
		{"a path beside the test", touch("scripts/tool/words.txt"), []string{
			"scripts/tool: its tests name scripts/tool/words.txt", "+ " + plainCmd + "./scripts/tool",
		}},
		{"paths a shell test names", touch("skills/setup/SKILL.md", "plugin/hooks.json"), []string{
			"internal/names: its tests name plugin/hooks.json", "+ " + plainCmd + "./internal/names",
		}},
		{"paths no test names", touch("docs/unnamed.md", "docs/e2e-only.md", "docs/evidence/run/main.txt", "scripts/unnamed.sh", "plugin/other.json",
			"changelog.d/1.fixed.md", "ci/signers", ".claude-plugin/marketplace.json", "NOTES.md", "internal/low/README.md"), []string{
			".claude-plugin/marketplace.json: no test names it",
			"NOTES.md: no test names it",
			"changelog.d/1.fixed.md: no test names it",
			"ci/signers: no test names it",
			"docs/e2e-only.md: no test names it",
			"docs/evidence/run/main.txt: no test names it",
			"docs/unnamed.md: no test names it",
			"internal/low/README.md: no test names it",
			"plugin/other.json: no test names it",
			"scripts/unnamed.sh: no test names it",
			"no test to run",
		}},
		{"code and documentation", merge(touch("internal/alone/alone.go"), touch("spec/mash.json", "NOTES.md")), []string{
			"NOTES.md: no test names it",
			"internal/alone: changed: internal/alone/alone.go",
			"internal/specdir: its tests name spec/mash.json",
			"+ " + plainCmd + "./internal/alone ./internal/specdir",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := change(t, c.files)
			var out, errs bytes.Buffer
			code := run([]string{"-n", base}, &out, &errs)
			if want := strings.Join(c.lines, "\n") + "\n"; out.String() != want || code != 0 || errs.Len() != 0 {
				t.Errorf("exit %d\n%s\nwant\n%s\nstderr %s", code, &out, want, &errs)
			}
		})
	}
}

// What cannot be worked out fails, and says why.
func TestRunFailedChoice(t *testing.T) {
	change(t, map[string]string{"internal/top/top.go": "package top\n\nimport _ \"example.com/m/internal/none\"\n"})
	for name, base := range map[string]string{"an unknown base": "0123456789012345678901234567890123456789", "a module that does not load": "HEAD^"} {
		var out, errs bytes.Buffer
		if code := run([]string{"-n", base}, &out, &errs); code != 1 || !strings.HasPrefix(errs.String(), "ci-test-changed: cannot choose the tests: ") {
			t.Errorf("%s: exit %d: %s%s", name, code, &out, &errs)
		}
	}
	var out, errs bytes.Buffer
	if code := run(nil, &out, &errs); code != 2 || !strings.Contains(errs.String(), "usage:") {
		t.Errorf("no base: exit %d: %s", code, &errs)
	}
}

// Without -n the tests run: exit 0 when they pass, 1 when one fails, and a failure does not keep the later commands from
// running. In a long package a test of a file that did not change does not run.
func TestRunTests(t *testing.T) {
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	base := change(t, touch("internal/low/low.go", "cmd/mashctl/endpoint_test.go"))
	if err := os.WriteFile("cmd/mashctl/broken_test.go", []byte("package main\n\nimport \"testing\"\n\nfunc TestBroken(t *testing.T) { t.Fatal(\"ran\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	code := run([]string{base}, &out, &errs)
	for _, want := range []string{"ok  \texample.com/m/internal/low", "ok  \texample.com/m/cmd/mashctl"} {
		if code != 0 || !strings.Contains(out.String(), want) {
			t.Fatalf("exit %d, want %q: %s%s", code, want, &out, &errs)
		}
	}
	t.Chdir(here)
	broken := touch("cmd/mashctl/endpoint_test.go")
	broken["internal/low/low.go"] = "package low\n\nconst X = 2\n"
	base = change(t, broken)
	out.Reset()
	if code := run([]string{base}, &out, &errs); code != 1 || !strings.Contains(out.String(), "--- FAIL: TestLow") || !strings.Contains(out.String(), "ok  \texample.com/m/cmd/mashctl") {
		t.Fatalf("exit %d: %s%s", code, &out, &errs)
	}
}

// The package at the module root is one folder like any other: its test data is part of it.
func TestRootPackagePaths(t *testing.T) {
	pkgs := map[string]*pkg{".": {}}
	for _, p := range []string{"mash.go", "testdata/api.txt", "testdata/x.go", "testdata/x.md"} {
		if owners, _ := classify(p, pkgs); len(owners) != 1 || owners[0] != "." {
			t.Errorf("classify(%q) = %q", p, owners)
		}
	}
}
