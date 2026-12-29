package release

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// runGoCaches runs scripts/ci-go-caches kind with the given environment and returns its stdout and the lines it wrote
// to $GITHUB_ENV.
func runGoCaches(t *testing.T, kind string, env ...string) (string, string) {
	t.Helper()
	ghEnv := filepath.Join(t.TempDir(), "github_env")
	if err := os.WriteFile(ghEnv, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "../../scripts/ci-go-caches", kind)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "GITHUB_ENV=" + ghEnv}, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ci-go-caches %s: %v\n%s", kind, err, out)
	}
	got, err := os.ReadFile(ghEnv)
	if err != nil {
		t.Fatal(err)
	}
	return string(out), string(got)
}

// makeSeed builds a seed dir for kind with a go-build entry and a go-mod entry, read-only like the real one.
func makeSeed(t *testing.T, root, kind string) string {
	t.Helper()
	seed := filepath.Join(root, kind)
	for _, d := range []string{"go-build/ab", "go-mod/cache"} {
		if err := os.MkdirAll(filepath.Join(seed, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(seed, "go-build/ab/entry"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "go-mod/cache/sentinel"), []byte("mod-entry"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"go-build/ab", "go-build", "go-mod/cache", "go-mod", "."} {
		if err := os.Chmod(filepath.Join(seed, d), 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})
	return seed
}

// A runner with MASH_CI_WARM=1 and a read-only seed gets its own writable copy, and GOCACHE, GOMODCACHE and the lint cache point at it.
func TestCIGoCaches_copiesAReadOnlySeed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write a read-only seed")
	}
	root, tmp := t.TempDir(), t.TempDir()
	makeSeed(t, root, "race")
	out, env := runGoCaches(t, "race", "MASH_CI_WARM=1", "MASH_GO_SEED="+root, "RUNNER_TEMP="+tmp, "MASH_GO_SEED_SKIP_OWNER_CHECK=1")
	dest := filepath.Join(tmp, "go-seed-race")
	for _, want := range []string{"GOCACHE=" + dest + "/go-build", "GOMODCACHE=" + dest + "/go-mod", "GOLANGCI_LINT_CACHE=" + dest + "/golangci", "-modcacherw"} {
		if !strings.Contains(env, want) {
			t.Errorf("GITHUB_ENV lacks %q:\n%s", want, env)
		}
	}
	if !strings.Contains(out, "per-job copy of the seed") {
		t.Errorf("stdout does not say the seed was copied:\n%s", out)
	}
	// The seed's entries arrived with their contents.
	for rel, want := range map[string]string{"go-build/ab/entry": "x", "go-mod/cache/sentinel": "mod-entry"} {
		got, err := os.ReadFile(filepath.Join(dest, rel))
		if err != nil || string(got) != want {
			t.Errorf("copied %s = %q, %v; want %q", rel, got, err, want)
		}
	}
	// The copy is writable and the seed is untouched.
	if err := os.WriteFile(filepath.Join(dest, "go-build/ab/new"), []byte("y"), 0o644); err != nil {
		t.Errorf("the copy is not writable: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "race/go-build/ab/new")); err == nil {
		t.Error("a write to the copy reached the seed")
	}
}

// With no seed, a seed this user can write or own, or a runner that is not warm, the shared caches stay: no env is written,
// and the output says which path was taken.
func TestCIGoCaches_fallsBackToTheSharedCaches(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write a read-only seed")
	}
	tmp := t.TempDir()
	out, env := runGoCaches(t, "race", "MASH_CI_WARM=1", "MASH_GO_SEED="+t.TempDir(), "RUNNER_TEMP="+tmp)
	if env != "" || !strings.Contains(out, "SHARED (no seed at") {
		t.Errorf("no seed: env %q, out %q", env, out)
	}

	root := t.TempDir()
	seed := makeSeed(t, root, "race")
	if err := os.Chmod(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	skip := "MASH_GO_SEED_SKIP_OWNER_CHECK=1"
	out, env = runGoCaches(t, "race", "MASH_CI_WARM=1", "MASH_GO_SEED="+root, "RUNNER_TEMP="+tmp, skip)
	if env != "" || !strings.Contains(out, "SHARED (the seed at") || !strings.Contains(out, "not trusted") {
		t.Errorf("writable seed: env %q, out %q", env, out)
	}

	// A writable directory nested inside an otherwise read-only seed is refused too.
	root = t.TempDir()
	seed = makeSeed(t, root, "race")
	if err := os.Chmod(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, "golangci"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(seed, 0o555); err != nil {
		t.Fatal(err)
	}
	out, env = runGoCaches(t, "race", "MASH_CI_WARM=1", "MASH_GO_SEED="+root, "RUNNER_TEMP="+tmp, skip)
	if env != "" || !strings.Contains(out, "SHARED (the seed at") {
		t.Errorf("nested writable dir: env %q, out %q", env, out)
	}

	// A symlink anywhere in the seed (here to a writable dir) is refused: cp -a would keep it.
	root = t.TempDir()
	seed = makeSeed(t, root, "race")
	if err := os.Chmod(filepath.Join(seed, "go-mod/cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(seed, "go-mod/cache/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(seed, "go-mod/cache"), 0o555); err != nil {
		t.Fatal(err)
	}
	out, env = runGoCaches(t, "race", "MASH_CI_WARM=1", "MASH_GO_SEED="+root, "RUNNER_TEMP="+tmp, skip)
	if env != "" || !strings.Contains(out, "symlink") {
		t.Errorf("symlink in the seed: env %q, out %q", env, out)
	}

	// Without the test hook the owner check refuses this seed: its files are the test user's own.
	root = t.TempDir()
	makeSeed(t, root, "race")
	out, env = runGoCaches(t, "race", "MASH_CI_WARM=1", "MASH_GO_SEED="+root, "RUNNER_TEMP="+tmp)
	if env != "" || !strings.Contains(out, "owned by") {
		t.Errorf("owned seed: env %q, out %q", env, out)
	}

	out, env = runGoCaches(t, "race", "MASH_GO_SEED="+root, "RUNNER_TEMP="+tmp)
	if env != "" || out != "" {
		t.Errorf("not a warm runner: env %q, out %q", env, out)
	}
}

// goCacheCall is the one line a warming step runs, with the seed kind filled in.
const goCacheCall = "if [ -f scripts/ci-go-caches ]; then scripts/ci-go-caches %s; fi"

// goCacheJobs lists every job that warms its Go caches, with its seed kind. Every other job in every workflow must
// not run the script: the release jobs and reproducible build cold (a release is built from their output), adr-lint
// runs the checker built from the base commit, publish-check and codeql do not need it, and test-macos has no seed planned (operations,
// 2026-11-11). This pins workflow steps only: the script's own unit tests above run under `go test ./...` on every
// platform CI tests, macOS included, and the script avoids GNU-only find options for that reason.
var goCacheJobs = map[string]string{
	"ci.yml/conformance":       "check",
	"ci.yml/test-changed":      "check",
	"lint.yml/lint":            "check",
	"security.yml/govulncheck": "check",
}

// Each job in goCacheJobs runs the script, with its kind and exactly as pinned, before its setup-go step, and every
// other job runs it nowhere.
func TestWorkflows_goCacheStepsCallCIGoCaches(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for file, w := range all(t) {
		for name, j := range w.Jobs {
			key := file + "/" + name
			kind, want := goCacheJobs[key]
			called, setupGo := -1, -1
			for i, st := range j.Steps {
				if strings.Contains(st.Run, "ci-go-caches") {
					if called >= 0 {
						t.Errorf("%s: more than one step runs ci-go-caches", key)
					}
					called = i
					if want && st.Run != fmt.Sprintf(goCacheCall, kind) {
						t.Errorf("%s: step runs %q, want %q", key, st.Run, fmt.Sprintf(goCacheCall, kind))
					}
				}
				if strings.HasPrefix(st.Uses, "actions/setup-go@") && setupGo < 0 {
					setupGo = i
				}
			}
			switch {
			case want:
				seen[key] = true
				if called < 0 {
					t.Errorf("%s: no step runs ci-go-caches %s", key, kind)
				} else if setupGo < 0 || called > setupGo {
					t.Errorf("%s: ci-go-caches must run before setup-go (step %d, setup-go %d)", key, called, setupGo)
				}
			case called >= 0:
				t.Errorf("%s: this job must not run ci-go-caches", key)
			}
		}
	}
	for key := range goCacheJobs {
		if !seen[key] {
			t.Errorf("%s: job not found", key)
		}
	}
}

// The Linux test jobs (test-part, test-policy, test-eph) run their steps through the local action .github/actions/go-test, so the
// race warm-up step lives in that action: the action runs ci-go-caches race, exactly as pinned, before its setup-go step,
// and each job checks out first (a local action is read from the checkout) and calls the action with exactly the inputs
// below: ci.yml's two jobs name one part each (test-part also its shard), and the nightly job names none, so it runs both. Only the untagged part reads the
// forbidden words. Neither step has an if or a continue-on-error: with one, the job would pass without the tests.
func TestWorkflows_goCacheStepInTheSharedTestAction(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../../.github/actions/go-test/action.yml")
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		Runs struct {
			Steps []step `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	called, setupGo := -1, -1
	for i, st := range a.Runs.Steps {
		if strings.Contains(st.Run, "ci-go-caches") {
			called = i
			if st.Run != fmt.Sprintf(goCacheCall, "race") {
				t.Errorf("go-test action: step runs %q, want %q", st.Run, fmt.Sprintf(goCacheCall, "race"))
			}
		}
		if strings.HasPrefix(st.Uses, "actions/setup-go@") && setupGo < 0 {
			setupGo = i
		}
	}
	if called < 0 || setupGo < 0 || called > setupGo {
		t.Errorf("go-test action: ci-go-caches race must run before setup-go (step %d, setup-go %d)", called, setupGo)
	}
	words := "${{ vars.MASH_FORBIDDEN_WORDS }}"
	for jn, want := range map[string]map[string]any{
		"ci.yml/test-part":     {"part": "untagged", "shard": "${{ matrix.shard }}/2", "forbidden-words": words},
		"ci.yml/test-policy":   {"part": "policy"},
		"nightly.yml/test-eph": {"forbidden-words": words},
	} {
		f, j, _ := strings.Cut(jn, "/")
		steps := load(t, f).Jobs[j].Steps
		if len(steps) != 2 || !strings.HasPrefix(steps[0].Uses, "actions/checkout@") || steps[1].Uses != "./.github/actions/go-test" {
			t.Errorf("%s: steps must be actions/checkout then ./.github/actions/go-test, got %+v", jn, steps)
			continue
		}
		if !reflect.DeepEqual(steps[1].With, want) {
			t.Errorf("%s: the action's inputs are %v, want %v", jn, steps[1].With, want)
		}
		for _, st := range steps {
			if st.If != "" || st.ContinueOnError != nil {
				t.Errorf("%s: step %s has if/continue-on-error: %q %v", jn, st.Uses, st.If, st.ContinueOnError)
			}
		}
	}
}

// The parts of the go-test action split the suite: each part runs exactly the go vet and the test command stated here, with
// these packages and flags, and all runs both parts. The commands are read by running each part's steps with a stand-in go,
// and a part fails when any one of its commands does.
// scripts/ci-test-parts adds -race and -count=1 itself; its own tests hold it to that.
func TestGoTestAction_thePartsSplitTheSuite(t *testing.T) {
	b, err := os.ReadFile("../../.github/actions/go-test/action.yml")
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		Inputs map[string]struct {
			Default string `yaml:"default"`
		} `yaml:"inputs"`
		Runs struct {
			Steps []step `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	if got := a.Inputs["part"].Default; got != "all" {
		t.Errorf("part defaults to %q, want all (the nightly job names no part)", got)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\necho \"go $*\" >>\"$GO_LOG\"\n[ \"go $*\" != \"$GO_FAIL\" ]\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := a.Inputs["shard"].Default; got != "" {
		t.Errorf("shard defaults to %q, want empty (the nightly job runs everything)", got)
	}
	// run runs the steps of one part and shard up to the first that fails, with the command fail failing, and returns its go
	// vet and test commands, in order.
	run := func(part, shard, fail string) ([]string, error) {
		log := filepath.Join(t.TempDir(), "log")
		for _, st := range a.Runs.Steps {
			switch st.If {
			case "":
			case "${{ inputs.part != 'policy' }}":
				if part == "policy" {
					continue
				}
			case "${{ inputs.part != 'policy' && (inputs.shard == '' || startsWith(inputs.shard, '1/')) }}":
				if part == "policy" || shard != "" && !strings.HasPrefix(shard, "1/") {
					continue
				}
			case "${{ inputs.part != 'untagged' }}":
				if part == "untagged" {
					continue
				}
			default:
				t.Fatalf("step %q has an if this test does not understand: %q", st.Name, st.If)
			}
			if st.ContinueOnError != nil {
				t.Errorf("step %q must not set continue-on-error", st.Name)
			}
			if st.Run == "" {
				continue
			}
			// What GitHub runs for shell: bash. Another shell runs the step in another way than this test does.
			if st.Shell != "bash" {
				t.Errorf("step %q has shell %q, want bash", st.Name, st.Shell)
			}
			cmd := exec.Command("bash", "-e", "-o", "pipefail", "-c", st.Run)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "GO_LOG="+log, "GO_FAIL="+fail)
			if v, ok := st.Env["SHARD"]; ok {
				if v != "${{ inputs.shard }}" {
					t.Errorf("step %q: SHARD = %q", st.Name, v)
				}
				cmd.Env = append(cmd.Env, "SHARD="+shard)
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				return nil, fmt.Errorf("step %q: %w\n%s", st.Name, err, out)
			}
		}
		got, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, ln := range strings.Split(strings.TrimSpace(string(got)), "\n") {
			if strings.HasPrefix(ln, "go vet ") || strings.HasPrefix(ln, "go test ") || strings.HasPrefix(ln, "go run ") {
				out = append(out, ln)
			}
		}
		return out, nil
	}
	suite := func(part, shard string) []string {
		got, err := run(part, shard, "")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	untagged, policy, all := suite("untagged", ""), suite("policy", ""), suite("all", "")
	const test = "go run ./scripts/ci-test-parts -split ./cmd/mashctl/ -split ./internal/endpoint/ -split ./cmd/mash/ -parts "
	// The first shard vets too, the others only test.
	if got, want := suite("untagged", "1/2"), []string{"go vet ./...", test + "8 -timeout 30m -shard 1/2 ./..."}; !slices.Equal(got, want) {
		t.Errorf("shard 1/2 runs %q, want %q", got, want)
	}
	if got, want := suite("untagged", "2/2"), []string{test + "8 -timeout 30m -shard 2/2 ./..."}; !slices.Equal(got, want) {
		t.Errorf("shard 2/2 runs %q, want %q", got, want)
	}
	for _, tc := range []struct {
		part      string
		got, want []string
	}{
		{"untagged", untagged, []string{
			"go vet ./...",
			test + "4 -timeout 30m ./...",
		}},
		{"policy", policy, []string{
			"go vet -tags policy ./cmd/mashctl/ ./internal/policycheck/ ./internal/features/",
			"go run ./scripts/ci-test-parts -split ./cmd/mashctl/ -parts 4 -timeout 30m -tags policy ./cmd/mashctl/ ./internal/policycheck/ ./internal/features/",
		}},
	} {
		if !slices.Equal(tc.got, tc.want) {
			t.Errorf("part %s runs\n%s\nwant\n%s", tc.part, strings.Join(tc.got, "\n"), strings.Join(tc.want, "\n"))
		}
		for _, fail := range append(tc.want, "go mod verify") {
			if _, err := run(tc.part, "", fail); err == nil {
				t.Errorf("part %s passes although %q failed", tc.part, fail)
			}
		}
	}
	if both := slices.Concat(untagged, policy); !slices.Equal(both, all) {
		t.Errorf("the parts run %q, all runs %q", both, all)
	}
	// A value that names no part drops nothing.
	if got := suite("polcy", ""); !slices.Equal(got, all) {
		t.Errorf("an unknown part runs %q, want everything: %q", got, all)
	}
}
