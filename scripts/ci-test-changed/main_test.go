package main

import (
	"bytes"
	"go/build"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// module is a small repository with one of each thing the rule looks at: a chain of imports (low, mid, top), an import from
// a test only, one the policy build alone has and one the race build alone has, and tests that name paths in each of the ways the tests of this repository do.
var module = map[string]string{
	"go.mod": "module example.com/m\n\ngo 1.27\n",

	"internal/low/low.go":               "package low\n\nconst X = 1\n",
	"internal/low/low_test.go":          "package low\n\nimport \"testing\"\n\nfunc TestLow(t *testing.T) {\n\tif X != 1 {\n\t\tt.Fatal(X)\n\t}\n}\n",
	"internal/low/testdata/a.golden":    "a\n",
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
	"internal/raceonly/raceonly.go":     "package raceonly\n",
	"internal/raced/raced.go":           "package raced\n",
	"internal/raced/raced_test.go":      "//go:build race\n\npackage raced\n\nimport _ \"example.com/m/internal/raceonly\"\n",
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
	parts    = "go run ./scripts/ci-test-parts -split ./"
	inFour   = " -parts 4 -timeout 30m "
	quick    = parts + "cmd/mashctl" + inFour + "-skip ^(TestEndpoint|TestStrict|TestConformance$) ./cmd/mashctl"
	quickTag = parts + "cmd/mashctl" + inFour + "-tags policy -skip ^(TestEndpoint|TestStrict|TestConformance$) ./cmd/mashctl"
	plainCmd = "go test -count=1 -race -timeout 30m "
	tagCmd   = "go test -count=1 -race -timeout 30m -tags policy "
	without  = " (without ^(TestEndpoint|TestStrict|TestConformance$))"
)

func gitIn(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// setTreeTests replaces treeTests for one test.
func setTreeTests(t *testing.T, tests []treeTest) {
	was := treeTests
	treeTests = tests
	t.Cleanup(func() { treeTests = was })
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
	setTreeTests(t, nil) // TestChooseTreeTests has them
	merge := func(ms ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range ms {
			maps.Copy(out, m)
		}
		return out
	}
	for _, c := range []struct {
		name  string
		files map[string]string
		full  string   // the reason for the full suite
		lines []string // otherwise all that is printed, in order, the commands after "+ "
	}{
		{"go.mod", touch("go.mod"), "go.mod changed", nil},
		{"go.sum", map[string]string{"go.sum": "\n"}, "go.sum changed", nil},
		{"a workflow beside a package", touch(".github/workflows/ci.yml", "internal/alone/alone.go"), ".github/workflows/ci.yml changed", nil},
		{"this command", touch("scripts/ci-test-changed/main.go"), "scripts/ci-test-changed/main.go changed", nil},
		{"a path no rule knows", touch("LICENSE", "docs/named.md"), "LICENSE: no rule for this path", nil},
		{"a new top-level folder", map[string]string{"tools/x.json": "{}\n"}, "tools/x.json: no rule for this path", nil},
		{"a package that is gone", map[string]string{"internal/top/top.go": ""}, "internal/top/top.go: no rule for this path", nil},
		{"a Go file neither build compiles", touch("scripts/e2e/e2e_test.go"), "scripts/e2e/e2e_test.go: no rule for this path", nil},
		{"a data file of no package", touch("internal/orphan/testdata/x.golden"), "internal/orphan/testdata/x.golden: no rule for this path", nil},
		{"nothing", nil, "no path changed", nil},
		{"a file name with a newline and a quote", map[string]string{"docs/a\n\"b\".md": "x\n"}, "", []string{
			"docs/a\n\"b\".md: no test names it", "no package to test",
		}},

		{"a package and all that import it", touch("internal/low/low.go"), "", []string{
			"internal/bytest: its tests import internal/mid", // and not internal/usestest, which does not get bytest's tests
			"internal/low: changed: internal/low/low.go",
			"internal/mid: imports internal/low",
			"internal/top: imports internal/mid",
			"+ " + plainCmd + "./internal/bytest ./internal/low ./internal/mid ./internal/top",
		}},
		{"two files of a package, one of them a test", touch("internal/low/low.go", "internal/low/low_test.go", "internal/top/top.go"), "", []string{
			"internal/bytest: its tests import internal/mid",
			"internal/low: changed: internal/low/low.go and 1 more",
			"internal/mid: imports internal/low",
			"internal/top: changed: internal/top/top.go",
			"+ " + plainCmd + "./internal/bytest ./internal/low ./internal/mid ./internal/top",
		}},
		{"a package in a folder named like a test binary", touch("internal/leaf/leaf.go"), "", []string{
			"internal/dot.test: imports internal/leaf",
			"internal/leaf: changed: internal/leaf/leaf.go",
			"+ " + plainCmd + "./internal/dot.test ./internal/leaf",
		}},
		{"a data file of a package", touch("internal/low/testdata/a.golden"), "", []string{
			"internal/bytest: its tests import internal/mid",
			"internal/low: changed: internal/low/testdata/a.golden",
			"internal/mid: imports internal/low",
			"internal/top: imports internal/mid",
			"+ " + plainCmd + "./internal/bytest ./internal/low ./internal/mid ./internal/top",
		}},
		{"an embedded file", touch("internal/embeds/words.md"), "", []string{
			"internal/embeds: changed: internal/embeds/words.md",
			"+ " + plainCmd + "./internal/embeds",
		}},
		{"a file only a test embeds", touch("scripts/embedtest/only.txt"), "", []string{
			"scripts/embedtest: changed: scripts/embedtest/only.txt",
			"+ " + plainCmd + "./scripts/embedtest",
		}},
		{"an import only the race build has", touch("internal/raceonly/raceonly.go"), "", []string{
			"internal/raced: its tests import internal/raceonly",
			"internal/raceonly: changed: internal/raceonly/raceonly.go",
			"+ " + plainCmd + "./internal/raced ./internal/raceonly",
		}},
		{"a command the tests of another package build", touch("scripts/built/main.go"), "", []string{
			"internal/builds: its tests name scripts/built",
			"scripts/built: changed: scripts/built/main.go",
			"+ " + plainCmd + "./internal/builds ./scripts/built",
		}},
		{"a test of a command the tests of another package build", touch("scripts/built/main_test.go"), "", []string{
			"scripts/built: changed: scripts/built/main_test.go",
			"+ " + plainCmd + "./scripts/built",
		}},

		{"internal/endpoint runs in parts, with the other packages", touch("internal/endpoint/endpoint.go", "internal/alone/alone.go"), "", []string{
			"cmd/mash: imports internal/alone",
			"internal/alone: changed: internal/alone/alone.go",
			"internal/endpoint: changed: internal/endpoint/endpoint.go",
			"+ " + parts + "internal/endpoint" + inFour + "./cmd/mash ./internal/alone ./internal/endpoint",
		}},
		{"internal/endpoint and mashctl", touch("internal/endpoint/endpoint.go", "cmd/mashctl/unix.go"), "", []string{
			"cmd/mashctl: changed: cmd/mashctl/unix.go" + without,
			"internal/endpoint: changed: internal/endpoint/endpoint.go",
			"+ " + parts + "internal/endpoint" + inFour + "./internal/endpoint",
			"+ " + quick,
		}},

		{"mashctl through an import runs the quick tests", touch("cmd/mashctl/main.go"), "", []string{
			"cmd/mashctl: changed: cmd/mashctl/main.go" + without,
			"+ " + quick,
		}},
		{"mashctl and another command", touch("internal/alone/alone.go", "cmd/mashctl/unix.go"), "", []string{
			"cmd/mash: imports internal/alone",
			"cmd/mashctl: changed: cmd/mashctl/unix.go" + without,
			"internal/alone: changed: internal/alone/alone.go",
			"+ " + plainCmd + "./cmd/mash ./internal/alone",
			"+ " + quick,
		}},
		{"the slow tests of a changed test file", touch("cmd/mashctl/endpoint_test.go"), "", []string{
			"cmd/mashctl: changed: cmd/mashctl/endpoint_test.go" + without,
			"cmd/mashctl, also TestConformance TestEndpointAdd: in a changed test file",
			"+ " + quick,
			"+ " + plainCmd + "-run ^(TestConformance|TestEndpointAdd)$ ./cmd/mashctl",
		}},
		{"a deleted test file", map[string]string{"cmd/mashctl/endpoint_test.go": ""}, "", []string{
			"cmd/mashctl: changed: cmd/mashctl/endpoint_test.go" + without,
			"+ " + quick,
		}},
		{"a data file of mashctl", touch("cmd/mashctl/testdata/list.golden"), "", []string{
			"cmd/mashctl: changed: cmd/mashctl/testdata/list.golden" + without,
			"+ " + quick,
		}},

		{"an import only the policy build has", touch("internal/tagged/tagged.go"), "", []string{
			"cmd/mashctl: imports internal/tagged" + without,
			"internal/tagged: changed: internal/tagged/tagged.go",
			"+ " + plainCmd + "./internal/tagged",
			"+ " + quick,
		}},
		{"a policy-tagged file", touch("cmd/mashctl/policy.go"), "", []string{
			"cmd/mashctl: changed: cmd/mashctl/policy.go" + without,
			"cmd/mashctl, policy tag: the change touches the policy build" + without,
			"+ " + quick,
			"+ " + quickTag,
		}},
		{"a file of the policy build with another condition", touch("cmd/mashctl/policy_unix.go"), "", []string{
			"cmd/mashctl: changed: cmd/mashctl/policy_unix.go" + without,
			"cmd/mashctl, policy tag: the change touches the policy build" + without,
			"+ " + quick,
			"+ " + quickTag,
		}},
		{"a test file both builds compile beside a policy-tagged file", touch("cmd/mashctl/policy.go", "cmd/mashctl/endpoint_test.go"), "", []string{
			"cmd/mashctl: changed: cmd/mashctl/endpoint_test.go and 1 more" + without,
			"cmd/mashctl, policy tag: the change touches the policy build" + without,
			"cmd/mashctl, also TestConformance TestEndpointAdd: in a changed test file",
			"cmd/mashctl, policy tag, also TestConformance TestEndpointAdd: in a changed test file",
			"+ " + quick,
			"+ " + plainCmd + "-run ^(TestConformance|TestEndpointAdd)$ ./cmd/mashctl",
			"+ " + quickTag,
			"+ " + tagCmd + "-run ^(TestConformance|TestEndpointAdd)$ ./cmd/mashctl",
		}},
		{"a deleted policy-tagged file", map[string]string{"cmd/mashctl/policy.go": ""}, "", []string{
			"cmd/mashctl: changed: cmd/mashctl/policy.go" + without,
			"cmd/mashctl, policy tag: the change touches the policy build" + without,
			"+ " + quick,
			"+ " + quickTag,
		}},
		{"a file the policy build leaves out", touch("cmd/mashctl/policy_off.go"), "", []string{
			"cmd/mashctl: changed: cmd/mashctl/policy_off.go" + without,
			"+ " + quick,
		}},
		{"a policy-tagged test file", touch("cmd/mashctl/policy_test.go"), "", []string{
			"cmd/mashctl: changed: cmd/mashctl/policy_test.go" + without,
			"cmd/mashctl, policy tag: the change touches the policy build" + without,
			"cmd/mashctl, policy tag, also TestEndpointPolicy: in a changed test file",
			"+ " + quick,
			"+ " + quickTag,
			"+ " + tagCmd + "-run ^(TestEndpointPolicy)$ ./cmd/mashctl",
		}},
		{"internal/features", touch("internal/features/features.go"), "", []string{
			"cmd/mashctl: imports internal/policycheck" + without,
			"cmd/mashctl, policy tag: the change touches the policy build" + without,
			"internal/features: changed: internal/features/features.go",
			"internal/features, policy tag: the change touches the policy build",
			"internal/policycheck: imports internal/features",
			"internal/policycheck, policy tag: the change touches the policy build",
			"+ " + plainCmd + "./internal/features ./internal/policycheck",
			"+ " + quick,
			"+ " + quickTag,
			"+ " + tagCmd + "./internal/features ./internal/policycheck",
		}},

		{"a path in a literal", touch("docs/named.md"), "", []string{
			"internal/names: its tests name docs/named.md", "+ " + plainCmd + "./internal/names",
		}},
		{"a path in the middle of a literal", touch("docs/prose.md"), "", []string{
			"internal/names: its tests name docs/prose.md", "+ " + plainCmd + "./internal/names",
		}},
		{"a joined path", touch("contracts/joined.md"), "", []string{
			"internal/names: its tests name contracts/joined.md", "+ " + plainCmd + "./internal/names",
		}},
		{"a pattern", touch("docs/reference/mash-send.md"), "", []string{
			"internal/names: its tests name docs/reference/mash-send.md", "+ " + plainCmd + "./internal/names",
		}},
		{"a folder", touch("spec/mash.json"), "", []string{
			"internal/specdir: its tests name spec/mash.json", "+ " + plainCmd + "./internal/specdir",
		}},
		{"a path beside the test", touch("scripts/tool/words.txt"), "", []string{
			"scripts/tool: its tests name scripts/tool/words.txt", "+ " + plainCmd + "./scripts/tool",
		}},
		{"paths a shell test names", touch("skills/setup/SKILL.md", "plugin/hooks.json"), "", []string{
			"internal/names: its tests name plugin/hooks.json", "+ " + plainCmd + "./internal/names",
		}},
		{"paths no test names", touch("docs/unnamed.md", "docs/e2e-only.md", "docs/evidence/run/main.txt", "scripts/unnamed.sh", "plugin/other.json",
			"changelog.d/1.fixed.md", "ci/signers", ".claude-plugin/marketplace.json", "NOTES.md", "internal/low/README.md"), "", []string{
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
			"no package to test",
		}},
		{"code and documentation", merge(touch("internal/alone/alone.go"), touch("spec/mash.json", "NOTES.md")), "", []string{
			"NOTES.md: no test names it",
			"cmd/mash: imports internal/alone",
			"internal/alone: changed: internal/alone/alone.go",
			"internal/specdir: its tests name spec/mash.json",
			"+ " + plainCmd + "./cmd/mash ./internal/alone ./internal/specdir",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := change(t, c.files)
			var out, errs bytes.Buffer
			code := run([]string{"-n", base}, &out, &errs)
			want, wantCode := strings.Join(c.lines, "\n")+"\n", 0
			if c.full != "" {
				want, wantCode = "the full suite: "+c.full+"\n", 3
			}
			if out.String() != want || code != wantCode || errs.Len() != 0 {
				t.Errorf("exit %d, want %d\n%s\nwant\n%s\nstderr %s", code, wantCode, &out, want, &errs)
			}
		})
	}
}

// A Go file under cmd/, internal/ or scripts/ that is no test runs the tests that read the whole tree, but for those of a package
// that is chosen anyway.
func TestChooseTreeTests(t *testing.T) {
	setTreeTests(t, []treeTest{{"internal/low", "TestLow"}, {"internal/low", "TestMore"}, {"internal/names", "TestNames"}, {"internal/gone", "TestGone"}})
	both := []string{
		"internal/low, TestLow: reads the whole tree",
		"internal/low, TestMore: reads the whole tree",
		"internal/names, TestNames: reads the whole tree",
	}
	bothCmd := "+ " + plainCmd + "-run ^(TestLow|TestMore|TestNames)$ ./internal/low ./internal/names"
	alone := []string{"cmd/mash: imports internal/alone", "internal/alone: changed: internal/alone/alone.go"}
	aloneCmd := "+ " + plainCmd + "./cmd/mash ./internal/alone"
	for _, c := range []struct {
		name  string
		files map[string]string
		lines []string
	}{
		{"a changed file", touch("internal/alone/alone.go"), slices.Concat(alone, both, []string{aloneCmd, bothCmd})},
		{"an added file", map[string]string{"internal/alone/more.go": "package alone\n"}, slices.Concat(
			[]string{"cmd/mash: imports internal/alone", "internal/alone: changed: internal/alone/more.go"}, both, []string{aloneCmd, bothCmd})},
		{"a deleted file", map[string]string{"cmd/mashctl/unix.go": ""}, slices.Concat(
			[]string{"cmd/mashctl: changed: cmd/mashctl/unix.go" + without}, both, []string{"+ " + quick, bothCmd})},
		{"a renamed file", map[string]string{"internal/alone/alone.go": "", "internal/alone/new.go": module["internal/alone/alone.go"]}, slices.Concat(
			[]string{"cmd/mash: imports internal/alone", "internal/alone: changed: internal/alone/alone.go and 1 more"}, both, []string{aloneCmd, bothCmd})},
		{"a package that is chosen", touch("internal/low/low.go"), []string{
			"internal/bytest: its tests import internal/mid",
			"internal/low: changed: internal/low/low.go",
			"internal/mid: imports internal/low",
			"internal/top: imports internal/mid",
			"internal/names, TestNames: reads the whole tree",
			"+ " + plainCmd + "./internal/bytest ./internal/low ./internal/mid ./internal/top",
			"+ " + plainCmd + "-run ^(TestNames)$ ./internal/names",
		}},
		{"a test file", touch("cmd/mashctl/strict_test.go"), []string{
			"cmd/mashctl: changed: cmd/mashctl/strict_test.go" + without,
			"cmd/mashctl, also TestStrictSpec: in a changed test file",
			"+ " + quick,
			"+ " + plainCmd + "-run ^(TestStrictSpec)$ ./cmd/mashctl",
		}},
		{"a file under scripts", touch("scripts/built/main.go"), slices.Concat(
			[]string{"internal/builds: its tests name scripts/built", "scripts/built: changed: scripts/built/main.go"}, both,
			[]string{"+ " + plainCmd + "./internal/builds ./scripts/built", bothCmd})},
		{"a test file under scripts", touch("scripts/built/main_test.go"), []string{
			"scripts/built: changed: scripts/built/main_test.go",
			"+ " + plainCmd + "./scripts/built",
		}},
		{"a data file", touch("internal/low/testdata/a.golden"), []string{
			"internal/bytest: its tests import internal/mid",
			"internal/low: changed: internal/low/testdata/a.golden",
			"internal/mid: imports internal/low",
			"internal/top: imports internal/mid",
			"+ " + plainCmd + "./internal/bytest ./internal/low ./internal/mid ./internal/top",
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

// Each of treeTests is a test of its package that the plain build compiles: after a rename, -run would match nothing and pass.
func TestTreeTestsExist(t *testing.T) {
	for _, tt := range treeTests {
		files, err := filepath.Glob("../../" + tt.pkg + "/*_test.go")
		if err != nil {
			t.Fatal(err)
		}
		decl := regexp.MustCompile(`(?m)^func ` + tt.test + `\(t \*testing\.T\)`)
		if !slices.ContainsFunc(files, func(f string) bool {
			b, err := os.ReadFile(f)
			ok, merr := build.Default.MatchFile(filepath.Dir(f), filepath.Base(f))
			return err == nil && merr == nil && ok && decl.Match(b)
		}) {
			t.Errorf("no test %s in %s", tt.test, tt.pkg)
		}
	}
}

// What cannot be worked out is the full suite, not a pass.
func TestRunDoubtIsTheFullSuite(t *testing.T) {
	change(t, map[string]string{"internal/top/top.go": "package top\n\nimport _ \"example.com/m/internal/none\"\n"})
	for name, base := range map[string]string{"an unknown base": "0123456789012345678901234567890123456789", "a module that does not load": "HEAD^"} {
		var out, errs bytes.Buffer
		if code := run([]string{"-n", base}, &out, &errs); code != 3 || !strings.HasPrefix(out.String(), "the full suite: ") {
			t.Errorf("%s: exit %d: %s%s", name, code, &out, &errs)
		}
	}
	var out, errs bytes.Buffer
	if code := run(nil, &out, &errs); code != 2 || !strings.Contains(errs.String(), "usage:") {
		t.Errorf("no base: exit %d: %s", code, &errs)
	}
}

// Without -n the tests run: exit 0 when they pass, 1 when one fails, and a failure does not keep the later commands from running.
func TestRunTests(t *testing.T) {
	// The command runs ci-test-parts of the checkout: the fixture gets this repository's, and mashctl enough quick tests.
	src, err := os.ReadFile("../ci-test-parts/main.go")
	if err != nil {
		t.Fatal(err)
	}
	install := func() {
		t.Helper()
		for f, body := range map[string]string{
			"scripts/ci-test-parts/main.go": string(src),
			"cmd/mashctl/more_test.go":      "package main\n\nimport \"testing\"\n\nfunc TestE(t *testing.T) {}\nfunc TestF(t *testing.T) {}\nfunc TestG(t *testing.T) {}\n",
		} {
			if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	setTreeTests(t, nil)
	base := change(t, touch("internal/low/low.go", "cmd/mashctl/main.go", "internal/endpoint/endpoint.go"))
	install()
	var out, errs bytes.Buffer
	code := run([]string{base}, &out, &errs)
	for _, want := range []string{"ok  \texample.com/m/internal/low", "ok  \texample.com/m/internal/endpoint (part 4 of 4, 1 tests)", "ok  \texample.com/m/cmd/mashctl (part 4 of 4, 1 tests)"} {
		if code != 0 || !strings.Contains(out.String(), want) {
			t.Fatalf("exit %d, want %q: %s%s", code, want, &out, &errs)
		}
	}
	t.Chdir(here)
	broken := touch("cmd/mashctl/main.go")
	broken["internal/low/low.go"] = "package low\n\nconst X = 2\n"
	base = change(t, broken)
	install()
	out.Reset()
	if code := run([]string{base}, &out, &errs); code != 1 || !strings.Contains(out.String(), "--- FAIL: TestLow") || !strings.Contains(out.String(), "ok  \texample.com/m/cmd/mashctl") {
		t.Fatalf("exit %d: %s%s", code, &out, &errs)
	}
}

// CI builds main.go alone, from the base revision: a second file or an import from outside the standard library would break the
// job on every later pull request, not on the one that adds it.
func TestTheCommandIsOneFile(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || !slices.Equal(files, []string{"main.go", "main_test.go"}) {
		t.Errorf("files %v, %v", files, err)
	}
	out, err := exec.Command("go", "list", "-f", "{{join .Imports \" \"}}", ".").CombinedOutput()
	if err != nil || strings.Contains(string(out), ".") {
		t.Errorf("imports %s, %v", out, err)
	}
}

// The package at the module root is one folder like any other: its sources are read by the tree tests, and its test
// data is part of it.
func TestRootPackagePaths(t *testing.T) {
	for p, want := range map[string]bool{"mash.go": true, "example/main.go": true, "mash_test.go": false, "docs/x.go": false} {
		if got := treeSource(p); got != want {
			t.Errorf("treeSource(%q) = %v", p, got)
		}
	}
	pkgs := map[string]*pkg{".": {}}
	for _, p := range []string{"mash.go", "testdata/api.txt", "testdata/x.go", "testdata/x.md"} {
		owners, _, ok := classify(p, pkgs)
		if !ok || len(owners) != 1 || owners[0] != "." {
			t.Errorf("classify(%q) = %q, %v", p, owners, ok)
		}
	}
}
