package release

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/bogworks/mash/internal/testenv"
)

type step struct {
	ID               string            `yaml:"id"`
	Name             string            `yaml:"name"`
	If               string            `yaml:"if"`
	ContinueOnError  any               `yaml:"continue-on-error"`
	Uses             string            `yaml:"uses"`
	Run              string            `yaml:"run"`
	Shell            string            `yaml:"shell"`
	WorkingDirectory string            `yaml:"working-directory"`
	Env              map[string]string `yaml:"env"`
	With             map[string]any    `yaml:"with"`
}

// runsOn is a job's runs-on: a scalar as written, or a sequence of labels rendered as "[a, b]".
type runsOn string

// runsOnKey is a runs-on list in the fmt.Sprint form linuxLabels and macosLabels use: "[a b]".
func runsOnKey(r runsOn) string { return strings.ReplaceAll(string(r), ",", "") }

func (r *runsOn) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.SequenceNode {
		var l []string
		if err := n.Decode(&l); err != nil {
			return err
		}
		*r = runsOn("[" + strings.Join(l, ", ") + "]")
		return nil
	}
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	*r = runsOn(s)
	return nil
}

type job struct {
	Name            string            `yaml:"name"`
	If              string            `yaml:"if"`
	ContinueOnError any               `yaml:"continue-on-error"`
	Needs           any               `yaml:"needs"`
	Uses            string            `yaml:"uses"` // a reusable-workflow caller job
	With            map[string]any    `yaml:"with"`
	Outputs         map[string]string `yaml:"outputs"`
	TimeoutMinutes  int               `yaml:"timeout-minutes"`
	RunsOn          runsOn            `yaml:"runs-on"`
	Permissions     permissions       `yaml:"permissions"`
	Env             map[string]string `yaml:"env"`
	Strategy        struct {
		Matrix   map[string]any `yaml:"matrix"`
		FailFast *bool          `yaml:"fail-fast"`
	} `yaml:"strategy"`
	Steps []step `yaml:"steps"`
}

// permissions is a permissions: mapping of scope to access. The scalar forms (read-all, write-all) decode to the one entry
// "*" with that value, so a workflow that uses one (scorecard.yml, ADR 0189) still loads and fails any exact-map check.
type permissions map[string]string

func (p *permissions) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*p = permissions{"*": n.Value}
		return nil
	}
	m := map[string]string{}
	if err := n.Decode(&m); err != nil {
		return err
	}
	*p = m
	return nil
}

type workflow struct {
	On          any               `yaml:"on"`
	Permissions permissions       `yaml:"permissions"`
	Env         map[string]string `yaml:"env"`
	Jobs        map[string]job    `yaml:"jobs"`
}

func load(t *testing.T, name string) workflow {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("../../.github/workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	var w workflow
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return w
}

func all(t *testing.T) map[string]workflow {
	t.Helper()
	files, _ := filepath.Glob("../../.github/workflows/*.yml")
	if len(files) == 0 {
		t.Fatal("no workflows")
	}
	out := map[string]workflow{}
	for _, f := range files {
		out[filepath.Base(f)] = load(t, filepath.Base(f))
	}
	return out
}

// GitHub rejects the runner context in workflow-level and job-level env.
func TestWorkflows_noRunnerContextOutsideSteps(t *testing.T) {
	for name, w := range all(t) {
		for k, v := range w.Env {
			if strings.Contains(v, "runner.") {
				t.Errorf("%s: workflow env %s uses the runner context", name, k)
			}
		}
		for jn, j := range w.Jobs {
			for k, v := range j.Env {
				if strings.Contains(v, "runner.") {
					t.Errorf("%s: job %s env %s uses the runner context", name, jn, k)
				}
			}
		}
	}
}

func TestWorkflows_everyJobHasATimeout(t *testing.T) {
	for name, w := range all(t) {
		for jn, j := range w.Jobs {
			if j.Uses != "" {
				continue // a reusable-workflow caller job cannot set timeout-minutes; the called workflow does
			}
			// The full Linux suite under -race takes over 30 minutes on a slow runner: the nightly job that runs all of it on one
			// runner (ADR 0123) may take 75; every other job keeps 60, except the nightly policy end-to-end suite, whose tests alone take over an hour: 130 (ADR 0329).
			limit := 60
			if name == "nightly.yml" && jn == "test-eph" {
				limit = 75
			}
			if name == "nightly.yml" && jn == "policy-e2e" {
				limit = 130
			}
			if j.TimeoutMinutes <= 0 || j.TimeoutMinutes > limit {
				t.Errorf("%s: job %s has timeout-minutes %d", name, jn, j.TimeoutMinutes)
			}
		}
	}
}

var shaRef = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func TestWorkflows_everyActionIsPinnedToACommit(t *testing.T) {
	for name, w := range all(t) {
		for jn, j := range w.Jobs {
			if j.Uses != "" {
				// No workflow calls a reusable workflow of another repository (workflows_selfhosted_test.go); a local one
				// is not an action to pin.
				continue
			}
			for _, s := range j.Steps {
				if s.Uses == "" || strings.HasPrefix(s.Uses, "./") {
					continue
				}
				if _, ref, ok := strings.Cut(s.Uses, "@"); !ok || !shaRef.MatchString(ref) {
					t.Errorf("%s: job %s uses %q, not pinned to a full commit", name, jn, s.Uses)
				}
			}
		}
	}
}

// permissionedJobs are the release jobs that set permissions of their own; every other job takes the workflow's
// contents: read.
var permissionedJobs = map[string]bool{"guard": true, "draft": true, "attest": true, "sums": true, "attest-sbom": true, "sbom": true, "dry-run-verify": true, "dry-run-notes": true}

func TestRelease_isTriggeredOnlyByVersionTagsAndPinsTheBuild(t *testing.T) {
	w := load(t, "release.yml")
	on, _ := w.On.(map[string]any)
	if len(on) != 2 || on["push"] == nil {
		t.Fatalf("release.yml must trigger only on push of tags and workflow_dispatch (the dry run), got %v", w.On)
	}
	if _, ok := on["workflow_dispatch"]; !ok {
		t.Fatalf("release.yml has no workflow_dispatch trigger: %v", w.On)
	}
	push := on["push"].(map[string]any)
	if len(push) != 1 || fmt.Sprint(push["tags"]) != "[v*]" {
		t.Fatalf("release.yml push trigger: %v", push)
	}
	if w.Env["GOTOOLCHAIN"] != Toolchain || w.Env["CGO_ENABLED"] != "0" {
		t.Errorf("env pins: %v (want GOTOOLCHAIN %s, CGO_ENABLED 0)", w.Env, Toolchain)
	}
	if w.Permissions["contents"] != "read" || len(w.Permissions) != 1 {
		t.Errorf("workflow permissions: %v (want contents: read only)", w.Permissions)
	}
	for jn, j := range w.Jobs {
		if !permissionedJobs[jn] && len(j.Permissions) != 0 {
			t.Errorf("job %s widens permissions: %v", jn, j.Permissions)
		}
	}
	if w.Jobs["draft"].Permissions["contents"] != "write" {
		t.Error("the draft job needs contents: write")
	}
}

func TestRelease_buildsExactlyTheFourTargetsTwiceInFreshClones(t *testing.T) {
	w := load(t, "release.yml")
	b := w.Jobs["build"]
	inc, _ := b.Strategy.Matrix["include"].([]any)
	var got []string
	for _, e := range inc {
		m := e.(map[string]any)
		got = append(got, fmt.Sprintf("%v/%v", m["goos"], m["goarch"]))
	}
	sort.Strings(got)
	var want []string
	for _, tg := range Targets {
		want = append(want, tg.GOOS+"/"+tg.GOARCH)
	}
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("matrix targets %v, want %v", got, want)
	}
	runs := map[string]string{} // program -> its build-twice step
	for _, st := range b.Steps {
		if strings.Contains(st.Run, "build-twice") {
			for _, p := range Programs {
				if strings.Contains(st.Run, `"dist/$name" `+p+"\n") {
					runs[p] = st.Run
				}
			}
		}
	}
	for _, p := range Programs {
		run := runs[p]
		for _, must := range []string{`scripts/build-twice "$GOOS_T" "$GOARCH_T" "$version" "$commit"`, p + "-${GOOS_T}-${GOARCH_T}"} {
			if !strings.Contains(run, must) {
				t.Errorf("the %s build step lacks %q:\n%s", p, must, run)
			}
		}
		if strings.Contains(run, "-tags") {
			t.Error("the release build passes build tags")
		}
	}
}

func TestRelease_jobOrderAndDraftOnly(t *testing.T) {
	w := load(t, "release.yml")
	need := func(j string) string { return strings.Join(jobNeeds(w.Jobs[j].Needs), ",") }
	sorted := func(j string) string {
		n := jobNeeds(w.Jobs[j].Needs)
		sort.Strings(n)
		return strings.Join(n, ",")
	}
	if need("build") != "guard" || sorted("draft") != "attest,attest-sbom,build,sbom,sums" {
		t.Fatalf("job order: build needs %s, draft needs %s", need("build"), need("draft"))
	}
	if need("sbom") != "build" || need("attest-sbom") != "sbom" || sorted("attest") != "build,sums" || sorted("sums") != "build,sbom" {
		t.Fatalf("job order: sbom needs %s, attest-sbom %s, attest %s, sums %s", need("sbom"), need("attest-sbom"), need("attest"), need("sums"))
	}
	var run string
	for _, s := range w.Jobs["draft"].Steps {
		run += s.Run
	}
	if !strings.Contains(run, "gh release create") || !strings.Contains(run, "--draft") || !strings.Contains(run, "--verify-tag") {
		t.Errorf("the draft job must create a draft release and verify the tag:\n%s", run)
	}
	if strings.Contains(run, "gh release edit") || strings.Contains(run, "--latest") || strings.Contains(run, "gh release upload") {
		t.Errorf("the draft job publishes or edits beyond creating a draft:\n%s", run)
	}
}

// The guard's tag-name check is run, not just read: good names pass, malformed ones fail.
func TestRelease_tagNameGuardAcceptsOnlyVersionTags(t *testing.T) {
	w := load(t, "release.yml")
	var line string
	for _, s := range w.Jobs["guard"].Steps {
		for _, ln := range strings.Split(s.Run, "\n") {
			if strings.Contains(ln, "=~") && strings.Contains(ln, "GITHUB_REF_NAME") {
				line = ln
			}
		}
	}
	if line == "" {
		t.Fatal("the guard does not check the tag name")
	}
	for name, ok := range map[string]bool{"v0.1.0": true, "v10.20.30": true, "v0.1": false, "0.1.0": false, "v0.1.0-rc1": false, "v0.1.0\nx": false, "vX.Y.Z": false, "v01.2.3x": false} {
		cmd := exec.Command("bash", "-c", line) // Actions runs `run` steps with bash
		cmd.Env = append(os.Environ(), "GITHUB_REF_NAME="+name)
		err := cmd.Run()
		if (err == nil) != ok {
			t.Errorf("tag %q: accepted=%v, want %v", name, err == nil, ok)
		}
	}
	var run string
	for _, s := range w.Jobs["guard"].Steps {
		run += s.Run
	}
	for _, must := range []string{"cat-file -t", "BEGIN SSH SIGNATURE", "BEGIN PGP SIGNATURE", "merge-base --is-ancestor"} {
		if !strings.Contains(run, must) {
			t.Errorf("the guard lacks %q", must)
		}
	}
}

// release-check requires check runs named by RequiredChecks: ci.yml must produce exactly those names.
func TestCI_producesTheCheckNamesTheGateRequires(t *testing.T) {
	w := load(t, "ci.yml")
	var names []string
	for jn, j := range w.Jobs {
		if jn == "test-part" { // the one matrixed job: one check per shard, none of them a required one
			shards, _ := j.Strategy.Matrix["shard"].([]any)
			for _, sh := range shards {
				names = append(names, strings.ReplaceAll(j.Name, "${{ matrix.shard }}", fmt.Sprint(sh)))
			}
			continue
		}
		if len(j.Strategy.Matrix) != 0 {
			t.Errorf("job %s is matrixed: a check name must be exactly the job's name", jn)
		}
		if j.Name != "" {
			names = append(names, j.Name)
		} else {
			names = append(names, jn)
		}
	}
	sort.Strings(names)
	want := append(append([]string{}, RequiredChecks...), ciOnlyJobs...)
	sort.Strings(want)
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("ci.yml produces %v but release-check requires %v", names, want)
	}
	if w.Env["GOTOOLCHAIN"] != Toolchain {
		t.Errorf("ci.yml GOTOOLCHAIN = %q, want %s", w.Env["GOTOOLCHAIN"], Toolchain)
	}
}

// Nothing in the release workflow can route around a failed guard or a failed build: no conditions, no
// continue-on-error, strict shell options in every script that compares or publishes.
func TestRelease_noJobOrStepCanBypassAFailure(t *testing.T) {
	w := load(t, "release.yml")
	for jn, j := range w.Jobs {
		if j.ContinueOnError != nil {
			t.Errorf("job %s has continue-on-error: %v", jn, j.ContinueOnError)
		}
		if want, ok := jobConditions[jn]; j.If != want {
			t.Errorf("job %s has if %q, want %q (listed in jobConditions: %v)", jn, j.If, want, ok)
		}
		for _, st := range j.Steps {
			if jn == "test-macos" && (st.Name == "Leave nothing behind" || st.Name == "No test process left running") {
				continue // the advisory macOS leg's cleanup and its stray-process check run after a failed go test: always() is the point (cleanup also needs `|| true`)
			}
			if st.If != "" || st.ContinueOnError != nil {
				t.Errorf("job %s step %q has if/continue-on-error: %q %v", jn, st.Name, st.If, st.ContinueOnError)
			}
			if strings.Contains(st.Run, "|| true") || strings.Contains(st.Run, "|| :") {
				t.Errorf("job %s step %q swallows a failure", jn, st.Name)
			}
			if (jn == "build" || jn == "draft") && st.Run != "" && !strings.Contains(st.Run, "set -euo pipefail") && !strings.Contains(st.Run, "set -eu") {
				// a one-line step is fine, a script that compares or publishes must be strict
				if strings.Count(st.Run, "\n") > 1 {
					t.Errorf("job %s step %q is a script without set -e", jn, st.Name)
				}
			}
		}
	}
}

// jobConditions are the only job-level conditions release.yml has: the event split between a tag push and the dry run
// (workflow_dispatch). Every other job has none. None of them is a status function that could run a job after a failure,
// except that every job downstream of build carries one that also demands its direct needs' success (see
// TestRelease_everyJobBelowBuildHasAStatusFunction). On a push the guard succeeds, so these behave as the implicit success().
// allFourSucceeded is what draft and dry-run-verify demand of the jobs they wait for (the name predates sums).
const dryRunNotesIf = "${{ !cancelled() && github.event_name == 'workflow_dispatch' && github.ref == 'refs/heads/main' }}"

const allFourSucceeded = "needs.build.result == 'success' && needs.sums.result == 'success' && needs.attest.result == 'success' && needs.sbom.result == 'success' && needs['attest-sbom'].result == 'success'"

var jobConditions = map[string]string{
	"guard":          "${{ github.event_name == 'push' }}",
	"draft":          "${{ !cancelled() && github.event_name == 'push' && " + allFourSucceeded + " }}",
	"build":          "${{ !cancelled() && (needs.guard.result == 'success' || (github.event_name == 'workflow_dispatch' && github.ref == 'refs/heads/main' && needs.guard.result == 'skipped')) }}",
	"attest":         "${{ !cancelled() && needs.build.result == 'success' && needs.sums.result == 'success' }}",
	"sums":           "${{ !cancelled() && needs.build.result == 'success' && needs.sbom.result == 'success' }}",
	"sbom":           "${{ !cancelled() && needs.build.result == 'success' }}",
	"attest-sbom":    "${{ !cancelled() && needs.sbom.result == 'success' }}",
	"dry-run-verify": "${{ !cancelled() && github.event_name == 'workflow_dispatch' && github.ref == 'refs/heads/main' && " + allFourSucceeded + " }}",
	"dry-run-notes":  dryRunNotesIf,
	"test-macos":     "${{ github.event_name == 'push' }}", // a tag push only: never the dry run (a queued Mac job would hold the next dry run)
}

// ci.yml's check names are the job names, except the test jobs' explicit names: a name that differs from
// the job id, a condition or a matrix on a required job would silently make the gate refuse every candidate.
func TestCI_requiredJobsKeepTheirCheckNames(t *testing.T) {
	for jn, j := range load(t, "ci.yml").Jobs {
		if want, ok := map[string]string{"test": "test (linux)", "test-part": "test (linux, part ${{ matrix.shard }} of 2)", "test-policy": "test (linux, policy)", "test-changed": "test (changed)"}[jn]; ok {
			// The check name differs from the job id on purpose, and no matrix may rename it.
			if j.Name != want {
				t.Errorf("the %s job is named %q, want exactly %s", jn, j.Name, want)
			}
		} else if j.Name != "" && j.Name != jn {
			t.Errorf("job %s is named %q: its check run would not be called %q", jn, j.Name, jn)
		}
		if jn == "reproducible" {
			if j.Name != "reproducible" {
				t.Errorf("the reproducible job must set name: reproducible explicitly (the gate requires that exact check name)")
			}
			// The only condition is the heavy-job one: a push always runs it (the candidate is a commit on main) and only a
			// docs-only pull request skips it.
			if j.If != heavyIf || len(j.Strategy.Matrix) != 0 || j.ContinueOnError != nil {
				t.Errorf("the reproducible job must run under the heavy-job condition only, unmatrixed and strictly: %+v", j)
			}
		}
	}
}

// Only a push to main runs ci.yml: a commit on a release line has the checks of the queue's run (ADR 0289).
func TestCI_pushTrigger(t *testing.T) {
	on, _ := load(t, "ci.yml").On.(map[string]any)
	if got, want := fmt.Sprint(on["push"]), "map[branches:[main]]"; got != want {
		t.Errorf("ci.yml push trigger = %s, want %s", got, want)
	}
	// A filter here would leave the pull requests of a release line, and their queue drafts, without checks.
	if pr, ok := on["pull_request"]; !ok || pr != nil {
		t.Errorf("ci.yml pull_request trigger = %v (present %v), want present and unfiltered", pr, ok)
	}
}

// ci.yml's reproducible job builds all four release targets through the same script the release workflow uses, and
// says what the binary reports when it is wrong.
func TestCI_reproducibleJobUsesTheSharedScriptForEveryTarget(t *testing.T) {
	j := load(t, "ci.yml").Jobs["reproducible"]
	var run string
	for _, st := range j.Steps {
		run += st.Run + "\n"
	}
	for _, must := range []string{"scripts/build-twice", "linux/amd64", "linux/arm64", "darwin/arm64", "$GITHUB_SHA", "version"} {
		if !strings.Contains(run, must) {
			t.Errorf("the reproducible job lacks %q:\n%s", must, run)
		}
	}
	if !strings.Contains(run, "expected") {
		t.Error("a version mismatch must report what was printed and what was expected")
	}
}

// A new push cancels the superseded PR run, but never a run on main: the release gate reads main's check runs.
func TestCI_concurrencyNeverCancelsMain(t *testing.T) {
	b, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Concurrency struct {
			Group  string `yaml:"group"`
			Cancel any    `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
	}
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(w.Concurrency.Cancel) != "${{ github.event_name == 'pull_request' }}" {
		t.Fatalf("concurrency: %+v", w.Concurrency)
	}
	// A pending run is replaced by a newer one in its group even without cancel-in-progress, so runs on main must not
	// share a group: only a pull request's runs do.
	if !strings.Contains(w.Concurrency.Group, "github.event_name == 'pull_request' && github.ref || github.run_id") {
		t.Fatalf("concurrency group %q lets a run on main replace another pending one", w.Concurrency.Group)
	}
}

// bash 3.2 (macOS) does not stop `set -e` on a failing `[[ ]]` that stands alone, so a check written that way
// passes there while the same script refuses on Linux. Every `[[` must be the condition of an if/while or part of
// a && / || list; the guard test below runs the real script on whichever OS the tests run on.
func TestWorkflows_noBareDoubleBracketUnderSetE(t *testing.T) {
	for name, w := range all(t) {
		for jn, j := range w.Jobs {
			for _, st := range j.Steps {
				for _, ln := range strings.Split(st.Run, "\n") {
					if strings.HasPrefix(strings.TrimSpace(ln), "[[") {
						t.Errorf("%s job %s: a bare [[ ]] is ignored by set -e in bash 3.2: %q", name, jn, ln)
					}
				}
			}
		}
	}
	b, err := os.ReadFile("../../scripts/build-twice")
	if err != nil {
		t.Fatal(err)
	}
	for _, ln := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "[[") {
			t.Errorf("scripts/build-twice: a bare [[ ]] is ignored by set -e in bash 3.2: %q", ln)
		}
	}
}

// One part of the Linux suite failing must not hide the other's result: the two are separate jobs that do not need each other.
func TestCI_testJobsAreIndependent(t *testing.T) {
	w := load(t, "ci.yml")
	for _, jn := range []string{"test-part", "test-policy"} {
		j := w.Jobs[jn]
		if jn == "test-policy" && len(j.Strategy.Matrix) != 0 {
			t.Errorf("%s must not be matrixed", jn)
		}
		if n := fmt.Sprint(j.Needs); n != "changes" && n != "[changes]" {
			t.Errorf("%s needs %v, want only changes (the test jobs must not cancel or skip each other)", jn, j.Needs)
		}
	}
}

// noKeygen ends a test that could not make a key with ssh-keygen. A developer's machine (CI is not set) skips it only
// when there is no ssh-keygen at all. Every other failure, and any failure in CI, fails the test, so the test cannot
// silently stop running.
func noKeygen(t *testing.T, err error, out []byte) {
	t.Helper()
	if os.Getenv("CI") == "" && errors.Is(err, exec.ErrNotFound) {
		t.Skipf("no ssh-keygen: %v\n%s", err, out)
	}
	t.Fatalf("ssh-keygen could not make a key: %v\n%s", err, out)
}

// guardRepo makes a repository whose origin/main holds X, signing with a throwaway SSH key.
func guardRepo(t *testing.T) (dir, x string) {
	t.Helper()
	root := t.TempDir()
	dir = filepath.Join(root, "repo")
	run := func(args ...string) string {
		t.Helper()
		out, err := testenv.RunGit(append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "--bare", "origin.git")
	run("init", "-q", "-b", "main", "repo")
	g := func(args ...string) string { return run(append([]string{"-C", dir}, args...)...) }
	g("commit", "-q", "--allow-empty", "-m", "x")
	g("remote", "add", "origin", filepath.Join(root, "origin.git"))
	g("push", "-q", "origin", "main")
	g("fetch", "-q", "origin")
	key := filepath.Join(root, "k")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		noKeygen(t, err, out)
	}
	pub, _ := os.ReadFile(key + ".pub")
	if err := os.WriteFile(filepath.Join(root, "signers"), []byte("t@t "+string(pub)), 0o644); err != nil {
		t.Fatal(err)
	}
	g("config", "gpg.format", "ssh")
	g("config", "user.signingkey", key+".pub")
	g("config", "gpg.ssh.allowedSignersFile", filepath.Join(root, "signers"))
	return dir, g("rev-parse", "HEAD")
}

// The whole guard script is run against real tags: only an annotated, signed v<N.N.N> at a commit on main passes.
func TestRelease_guardScriptRefusesEveryBadTag(t *testing.T) {
	w := load(t, "release.yml")
	var script string
	for _, st := range w.Jobs["guard"].Steps {
		if strings.Contains(st.Run, "draft-guard") {
			continue // needs gh and the network; scripts/draft-guard has its own tests
		}
		script += st.Run + "\n"
	}
	dir, x := guardRepo(t)
	git := func(args ...string) {
		t.Helper()
		if out, err := testenv.RunGit(append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGuard := func(tag, sha string) error {
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GITHUB_REF_NAME="+tag, "GITHUB_SHA="+sha)
		return cmd.Run()
	}
	// tag makes a tag and pushes it, as the maintainer does; the guard judges origin's tag, not the checkout's.
	tag := func(args ...string) {
		t.Helper()
		git(append([]string{"tag"}, args...)...)
		for _, a := range args {
			if strings.HasPrefix(a, "v") {
				git("push", "-q", "origin", "refs/tags/"+a)
				return
			}
		}
	}
	tag("-s", "v0.1.0", "-m", "release", x)
	if err := runGuard("v0.1.0", x); err != nil {
		t.Fatalf("an annotated, signed tag on main was refused: %v", err)
	}
	// actions/checkout leaves the pushed tag as a lightweight ref to the commit (v0.1.1's run failed on that): the
	// guard still sees origin's annotated, signed tag.
	git("tag", "-f", "v0.1.0", x)
	if err := runGuard("v0.1.0", x); err != nil {
		t.Fatalf("the checkout's lightweight copy of a good tag was refused: %v", err)
	}
	// GitHub's docs do not say whether GITHUB_SHA on an annotated-tag push is the commit or the tag object, so the
	// workflow must not depend on it: the candidate is derived from the tag.
	tagObj := func(tag string) string {
		out, err := exec.Command("git", "-C", dir, "rev-parse", tag).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	if tagObj("v0.1.0") == x {
		t.Fatal("the annotated tag object has the commit's SHA")
	}
	if err := runGuard("v0.1.0", tagObj("v0.1.0")); err != nil {
		t.Fatalf("with GITHUB_SHA set to the tag object the guard refused a good tag: %v", err)
	}
	tag("v0.2.0", x)
	if err := runGuard("v0.2.0", x); err == nil {
		t.Error("a lightweight tag passed the guard")
	}
	git("-c", "tag.gpgSign=false", "tag", "-a", "v0.3.0", "-m", "unsigned", x)
	git("push", "-q", "origin", "refs/tags/v0.3.0")
	if err := runGuard("v0.3.0", x); err == nil {
		t.Error("an unsigned annotated tag passed the guard")
	}
	tag("-s", "v0.4", "-m", "bad name", x)
	if err := runGuard("v0.4", x); err == nil {
		t.Error("a malformed tag name passed the guard")
	}
	cutoverCases(t, dir, runGuard, git, tag)
	// A signed tag at a commit that is not on main.
	git("commit", "-q", "--allow-empty", "-m", "off main")
	out, _ := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	off := strings.TrimSpace(string(out))
	tag("-s", "v0.5.0", "-m", "off main", off)
	if err := runGuard("v0.5.0", off); err == nil {
		t.Error("a tag on a commit that is not on main passed the guard")
	}
}

// cutoverCases runs the guard against docs/release-cutover as it stands at the tag's commit: at or above the cutover version an
// annotated, unsigned tag passes; below it a signature is required; a lightweight tag fails everywhere; a present file that is
// not exactly one vN.N.N line fails closed; an absent file keeps the signature requirement. Each case sits on a new commit on main.
func cutoverCases(t *testing.T, dir string, runGuard func(tag, sha string) error, git func(args ...string), signed func(args ...string)) {
	t.Helper()
	head := func() string {
		out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	// commitCutover commits docs/release-cutover with content (nil removes it) on main and returns the commit.
	commitCutover := func(content *string) string {
		t.Helper()
		if content == nil {
			git("rm", "-q", "-f", "--ignore-unmatch", "docs/release-cutover")
			git("commit", "-q", "--allow-empty", "-m", "no cutover")
		} else {
			f := filepath.Join(dir, "docs", "release-cutover")
			if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f, []byte(*content), 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", "docs/release-cutover")
			git("commit", "-q", "--allow-empty", "-m", "cutover")
		}
		git("push", "-q", "origin", "main")
		return head()
	}
	unsigned := func(name, sha string) {
		t.Helper()
		git("-c", "tag.gpgSign=false", "tag", "-a", name, "-m", "unsigned", sha)
		git("push", "-q", "origin", "refs/tags/"+name)
	}
	light := func(name, sha string) {
		t.Helper()
		git("tag", name, sha)
		git("push", "-q", "origin", "refs/tags/"+name)
	}
	str := func(s string) *string { return &s }
	const header = "# The first release that is keyless.\n\n"
	c := commitCutover(str(header + "v0.4.0\n"))
	unsigned("v0.4.0", c)
	if err := runGuard("v0.4.0", c); err != nil {
		t.Errorf("an annotated, unsigned tag at the cutover version was refused: %v", err)
	}
	unsigned("v0.4.1", c)
	if err := runGuard("v0.4.1", c); err != nil {
		t.Errorf("an annotated, unsigned tag above the cutover was refused: %v", err)
	}
	unsigned("v0.10.0", c)
	if err := runGuard("v0.10.0", c); err != nil {
		t.Errorf("v0.10.0 is above v0.4.0 numerically but was refused: %v", err)
	}
	unsigned("v1.0.0", c)
	if err := runGuard("v1.0.0", c); err != nil {
		t.Errorf("a higher major version was refused: %v", err)
	}
	unsigned("v0.3.9", c)
	if err := runGuard("v0.3.9", c); err == nil {
		t.Error("an unsigned annotated tag below the cutover passed the guard")
	}
	signed("-s", "v0.3.8", "-m", "signed", c)
	if err := runGuard("v0.3.8", c); err != nil {
		t.Errorf("a signed tag below the cutover was refused: %v", err)
	}
	signed("-s", "v0.4.2", "-m", "signed", c)
	if err := runGuard("v0.4.2", c); err != nil {
		t.Errorf("a signed tag above the cutover was refused: %v", err)
	}
	light("v0.4.3", c)
	if err := runGuard("v0.4.3", c); err == nil {
		t.Error("a lightweight tag at or above the cutover passed the guard")
	}
	light("v0.3.7", c)
	if err := runGuard("v0.3.7", c); err == nil {
		t.Error("a lightweight tag below the cutover passed the guard")
	}
	// The cutover is read at the tag's commit: a higher cutover puts the same version below it.
	c2 := commitCutover(str("v0.10.0\n"))
	unsigned("v0.9.9", c2)
	if err := runGuard("v0.9.9", c2); err == nil {
		t.Error("v0.9.9 passed unsigned below a v0.10.0 cutover (a string compare would pass it)")
	}
	unsigned("v0.10.1", c2)
	if err := runGuard("v0.10.1", c2); err != nil {
		t.Errorf("v0.10.1 was refused above a v0.10.0 cutover: %v", err)
	}
	// A present file that is not exactly one version line fails closed, signed tag or not.
	for i, bad := range []struct{ what, body string }{
		{"two versions", "v0.4.0\nv0.5.0\n"},
		{"not a version", "latest\n"},
		{"no v", "0.4.0\n"},
		{"a suffix", "v0.4.0-rc1\n"},
		{"only comments", "# v0.4.0\n"},
		{"empty", ""},
	} {
		cc := commitCutover(str(bad.body))
		u, sg := fmt.Sprintf("v7.%d.0", i), fmt.Sprintf("v7.%d.1", i)
		unsigned(u, cc)
		signed("-s", sg, "-m", "signed", cc)
		for _, name := range []string{u, sg} {
			if err := runGuard(name, cc); err == nil {
				t.Errorf("tag %s passed with a malformed cutover file (%s): the guard must fail closed", name, bad.what)
			}
		}
	}
	// signed-from (ADR 0199): at or above it the tag must carry an SSH signature; below it nothing changes.
	sf := commitCutover(str(header + "v0.4.0\nsigned-from v0.6.1\n"))
	unsigned("v0.6.0", sf)
	if err := runGuard("v0.6.0", sf); err != nil {
		t.Errorf("an unsigned tag below signed-from was refused: %v", err)
	}
	signed("-s", "v0.6.1", "-m", "signed", sf)
	if err := runGuard("v0.6.1", sf); err != nil {
		t.Errorf("an SSH-signed tag at signed-from was refused: %v", err)
	}
	signed("-s", "v0.6.2", "-m", "signed", sf)
	if err := runGuard("v0.6.2", sf); err != nil {
		t.Errorf("an SSH-signed tag above signed-from was refused: %v", err)
	}
	unsigned("v0.6.3", sf)
	if err := runGuard("v0.6.3", sf); err == nil {
		t.Error("an unsigned annotated tag at or above signed-from passed the guard")
	}
	light("v0.6.4", sf)
	if err := runGuard("v0.6.4", sf); err == nil {
		t.Error("a lightweight tag above signed-from passed the guard")
	}
	for i, bad := range []struct{ what, body string }{
		{"below the cutover", "v0.4.0\nsigned-from v0.3.0\n"},
		{"two signed-from lines", "v0.4.0\nsigned-from v0.6.1\nsigned-from v0.6.1\n"},
		{"no v", "v0.4.0\nsigned-from 0.6.1\n"},
		{"no version", "v0.4.0\nsigned-from\n"},
		{"a trailing word", "v0.4.0\nsigned-from v0.6.1 now\n"},
		{"an unknown line", "v0.4.0\nsigned-from v0.6.1\nsomething else\n"},
	} {
		cc := commitCutover(str(bad.body))
		u, sg := fmt.Sprintf("v6.%d.0", i), fmt.Sprintf("v6.%d.1", i)
		unsigned(u, cc)
		signed("-s", sg, "-m", "signed", cc)
		for _, name := range []string{u, sg} {
			if err := runGuard(name, cc); err == nil {
				t.Errorf("tag %s passed with a malformed signed-from record (%s): the guard must fail closed", name, bad.what)
			}
		}
	}
	// The compare is numeric: v0.6.10 and v0.10.2 are above signed-from v0.6.1 (a string compare puts them below).
	for _, v := range []string{"v0.6.10", "v0.10.2"} {
		unsigned(v, sf)
		if err := runGuard(v, sf); err == nil {
			t.Errorf("an unsigned tag %s above signed-from v0.6.1 passed the guard", v)
		}
	}
	// A tag at or above signed-from with a PGP or X.509 block and no SSH signature is refused, and so is one that carries
	// both an SSH signature and such a block.
	forge := func(name, base, block string) {
		t.Helper()
		out, err := exec.Command("git", "-C", dir, "cat-file", "tag", base).Output()
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "tag")
		if err := os.WriteFile(f, append(out, []byte("\n"+block+"\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		obj, err := exec.Command("git", "-C", dir, "hash-object", "-t", "tag", "-w", f).Output()
		if err != nil {
			t.Fatal(err)
		}
		git("update-ref", "refs/tags/"+name, strings.TrimSpace(string(obj)))
		git("push", "-q", "-f", "origin", "refs/tags/"+name)
	}
	const pgp = "-----BEGIN PGP SIGNATURE-----\n\nAAAA\n-----END PGP SIGNATURE-----"
	const x509 = "-----BEGIN SIGNED MESSAGE-----\nAAAA\n-----END SIGNED MESSAGE-----"
	unsigned("v0.7.0", sf)
	forge("v0.7.0", "v0.7.0", pgp)
	if err := runGuard("v0.7.0", sf); err == nil {
		t.Error("a PGP-signed tag above signed-from passed the guard")
	}
	unsigned("v0.7.1", sf)
	forge("v0.7.1", "v0.7.1", x509)
	if err := runGuard("v0.7.1", sf); err == nil {
		t.Error("an X.509-signed tag above signed-from passed the guard")
	}
	signed("-s", "v0.7.2", "-m", "signed", sf)
	forge("v0.7.2", "v0.7.2", pgp)
	if err := runGuard("v0.7.2", sf); err == nil {
		t.Error("a tag with an SSH signature and a PGP block above signed-from passed the guard")
	}
	// The marker text alone is not a signature: the tag object must END in a complete BEGIN...END block.
	const sshBegin = "-----BEGIN SSH SIGNATURE-----"
	const sshEnd = "-----END SSH SIGNATURE-----"
	git("-c", "tag.gpgSign=false", "tag", "-a", "v0.7.3", "-m", "see "+sshBegin+" in the message", sf)
	git("push", "-q", "origin", "refs/tags/v0.7.3")
	if err := runGuard("v0.7.3", sf); err == nil {
		t.Error("an unsigned tag with the BEGIN marker in its message passed the guard")
	}
	unsigned("v0.7.4", sf)
	forge("v0.7.4", "v0.7.4", sshBegin+"\nAAAA")
	if err := runGuard("v0.7.4", sf); err == nil {
		t.Error("a tag with a BEGIN line and no END passed the guard")
	}
	unsigned("v0.7.5", sf)
	forge("v0.7.5", "v0.7.5", sshBegin+"\nAAAA\n"+sshEnd+"\ntrailing text")
	if err := runGuard("v0.7.5", sf); err == nil {
		t.Error("a tag whose signature block is followed by more text passed the guard")
	}
	unsigned("v0.7.6", sf)
	forge("v0.7.6", "v0.7.6", sshEnd+"\n"+sshBegin)
	if err := runGuard("v0.7.6", sf); err == nil {
		t.Error("a tag with END before BEGIN passed the guard")
	}
	// A real signed tag object ends in a complete block, so a block-shaped tail that is a genuine signature passes.
	signed("-s", "v0.7.7", "-m", "signed", sf)
	if err := runGuard("v0.7.7", sf); err != nil {
		t.Errorf("an SSH-signed tag object was refused: %v", err)
	}
	// Order in the record is not enforced: signed-from before the cutover line judges the same.
	rv := commitCutover(str(header + "signed-from v0.6.1\nv0.4.0\n"))
	unsigned("v0.6.5", rv)
	if err := runGuard("v0.6.5", rv); err == nil {
		t.Error("an unsigned tag at signed-from passed with the record reversed")
	}
	signed("-s", "v0.6.6", "-m", "signed", rv)
	if err := runGuard("v0.6.6", rv); err != nil {
		t.Errorf("an SSH-signed tag was refused with the record reversed: %v", err)
	}
	unsigned("v0.5.9", rv)
	if err := runGuard("v0.5.9", rv); err != nil {
		t.Errorf("an unsigned tag below signed-from was refused with the record reversed: %v", err)
	}
	// No cutover file: the signature is still required.
	n := commitCutover(nil)
	unsigned("v8.0.0", n)
	if err := runGuard("v8.0.0", n); err == nil {
		t.Error("an unsigned tag passed with no cutover file")
	}
	signed("-s", "v8.0.1", "-m", "signed", n)
	if err := runGuard("v8.0.1", n); err != nil {
		t.Errorf("a signed tag was refused with no cutover file: %v", err)
	}
}

// No release job reads GITHUB_SHA: whatever it holds on an annotated-tag push, the commit comes from the tag. The one
// exception is dry-run-verify, which runs only on a dispatch on main, where GITHUB_SHA is the dispatched commit (no tag).
func TestRelease_candidateIsDerivedFromTheTagNotGITHUB_SHA(t *testing.T) {
	w := load(t, "release.yml")
	for name, j := range w.Jobs {
		if name == "dry-run-verify" {
			if !strings.Contains(j.If, "github.event_name == 'workflow_dispatch'") || strings.Contains(j.If, "push") {
				t.Errorf("dry-run-verify reads GITHUB_SHA but may run on a push: %q", j.If)
			}
			continue
		}
		for _, st := range j.Steps {
			if strings.Contains(st.Run, "GITHUB_SHA") || strings.Contains(st.Env["X"], "github.sha") {
				t.Errorf("job %s step %q reads GITHUB_SHA", name, st.Name)
			}
		}
	}
}

// The notes step, run in a real repository with the tagged checkout's change log, writes the change log section of the
// released version (below 0.5.7, ADR 0105) or its release notes file (0.5.7 and later) as the notes with the
// compare link last, and refuses before any draft exists when the section or file is missing, does not open with prose,
// still holds the placeholder, or (0.5.7 and later) the change log entry fails the rubric.
func TestRelease_notesAreTheChangeLogSectionWithTheCompareLink(t *testing.T) {
	w := load(t, "release.yml")
	var script string
	for _, st := range w.Jobs["draft"].Steps {
		if strings.Contains(st.Run, "scripts/changelog release-page") {
			script = st.Run
		}
		if strings.Contains(st.Run, "scripts/changelog section") {
			t.Errorf("the notes step builds the release page from the change log section, not the release notes file:\n%s", st.Run)
		}
	}
	if script == "" {
		t.Fatal("no notes step")
	}
	if !strings.Contains(script, "scripts/changelog check-entry") {
		t.Errorf("the notes step does not hold the change log entry to the change-log rubric:\n%s", script)
	}
	for _, st := range w.Jobs["draft"].Steps {
		if strings.Contains(st.Run, "gh release create") && !strings.Contains(st.Run, "--notes-file dist/RELEASE-NOTES.md") {
			t.Errorf("the draft is not created from dist/RELEASE-NOTES.md:\n%s", st.Run)
		}
	}
	for _, bad := range []string{"git log", "--format='- %s"} {
		if strings.Contains(script, bad) {
			t.Errorf("the notes step still lists commit subjects (%q):\n%s", bad, script)
		}
	}
	if !strings.Contains(script, "scripts/changelog check-notes") {
		t.Errorf("the notes step does not check the notes:\n%s", script)
	}
	var usesGo bool
	for _, st := range w.Jobs["draft"].Steps {
		if strings.HasPrefix(st.Uses, "actions/setup-go@") {
			usesGo = true
		}
	}
	if !usesGo {
		t.Error("the draft job runs go run but has no setup-go step")
	}
	dir, x := guardRepo(t)
	g := func(args ...string) string {
		t.Helper()
		out, err := testenv.RunGit(append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	g("tag", "-s", "v0.1.0", "-m", "one", x)
	// The second change adds the two scripts; the sums job copies them into dist, and the draft job refuses a copy that is
	// not the repository's file at the tagged commit.
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range releaseScripts {
		body := []byte("#!/bin/sh\n# " + n + "\n")
		for _, p := range []string{filepath.Join(dir, "scripts", n), filepath.Join(dir, "dist", n)} {
			if err := os.WriteFile(p, body, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		g("add", "scripts/"+n)
	}
	// The public package's list of names, new since v0.1.0: the notes have to name what it lists.
	if err := os.MkdirAll(filepath.Join(dir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "testdata", "api.txt"), []byte("func Open() error\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g("add", "testdata/api.txt")
	g("commit", "-q", "-m", "second change")
	g("tag", "-s", "v0.2.0", "-m", "two", "HEAD")
	// The runner is Linux and has sha256sum; the test also runs where only shasum exists (macOS).
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "sha256sum"), []byte("#!/bin/sh\nexec shasum -a 256 \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	if _, err := exec.LookPath("sha256sum"); err != nil {
		path = shim + ":" + path
	}
	// The base comes from scripts/notes-base and the published-release list: stand-in gh reports v0.1.0 published.
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	nb, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "notes-base"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "notes-base"), nb, 0o755); err != nil {
		t.Fatal(err)
	}
	ghBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(ghBin, "gh"), []byte(`#!/bin/sh
echo '[{"tagName":"v0.1.0","isDraft":false,"isPrerelease":false}]'
`), 0o755); err != nil {
		t.Fatal(err)
	}
	// The step runs `go run ./scripts/changelog ...`: this repository's command, built once, stands in for it in the
	// scratch repository.
	clBin := filepath.Join(t.TempDir(), "changelog")
	if out, err := exec.Command("go", "build", "-o", clBin, filepath.Join(repoRoot(t), "scripts", "changelog")).CombinedOutput(); err != nil {
		t.Fatalf("building scripts/changelog: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(ghBin, "go"), []byte("#!/bin/sh\n[ \"$1 $2\" = \"run ./scripts/changelog\" ] || { echo \"unexpected go $*\" >&2; exit 1; }\nshift 2\nexec "+clBin+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runScript := func() ([]byte, error) {
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+ghBin+":"+path, "RUNNER_TEMP="+t.TempDir(), "GITHUB_REF_NAME=v0.2.0", "GITHUB_REPOSITORY=bogworks/mash", "GITHUB_SHA="+g("rev-parse", "v0.2.0"))
		return cmd.CombinedOutput()
	}
	// A script in dist that is not the repository's at the tagged commit stops the draft before anything is attached.
	if err := os.WriteFile(filepath.Join(dir, "dist", "install.sh"), []byte("#!/bin/sh\necho tampered\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runScript(); err == nil || !strings.Contains(string(out), "dist/install.sh is not scripts/install.sh") {
		t.Fatalf("a changed install.sh passed: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "install.sh"), []byte("#!/bin/sh\n# install.sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The draft does not make SHA256SUMS (the sums job did, and it was attested): without it the step fails.
	if out, err := runScript(); err == nil || !strings.Contains(string(out), "no SHA256SUMS") {
		t.Fatalf("a missing SHA256SUMS passed: %v\n%s", err, out)
	}
	listing := strings.Repeat("0", 64) + "  mash-linux-amd64\n"
	if err := os.WriteFile(filepath.Join(dir, "dist", "SHA256SUMS"), []byte(listing), 0o644); err != nil {
		t.Fatal(err)
	}
	words := strings.TrimSpace(strings.Repeat("word ", 45)) + "."
	setChangelog := func(section string) {
		t.Helper()
		cl := "# Changelog\n\n## [Unreleased]\n\n" + section + "## [0.1.0] - 2026-11-01\n\n### Added\n\n- old (a1b2c3d)\n"
		if err := os.WriteFile(filepath.Join(dir, "CHANGELOG.md"), []byte(cl), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	notes := func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "dist", "RELEASE-NOTES.md"))
		return string(b)
	}
	// No section for the version: the step fails before there is a draft.
	setChangelog("")
	if out, err := runScript(); err == nil || !strings.Contains(string(out), "no section") {
		t.Fatalf("a missing section passed: %v\n%s", err, out)
	}
	// A laundry list, a short summary and the placeholder all fail the same opening test the gate applies.
	for name, section := range map[string]string{
		"a list":        "## [0.2.0] - 2026-11-12\n\n### Added\n\n- one\n",
		"short summary": "## [0.2.0] - 2026-11-12\n\n### Summary\n\nToo short.\n\n### Upgrading\n\nNothing to do.\n",
		"placeholder":   "## [0.2.0] - 2026-11-12\n\n### Summary\n\nREPLACE THIS PARAGRAPH: " + words + "\n\n### Upgrading\n\nNothing to do.\n",
	} {
		setChangelog(section + "\n")
		if out, err := runScript(); err == nil {
			t.Fatalf("%s passed:\n%s", name, out)
		}
	}
	good := "### Summary\n\n" + words + "\n\n### Upgrading\n\nNothing to do.\n\n### Added\n\n- Two: `Open`.\n"
	// Notes that do not name a new public name stop the step.
	setChangelog("## [0.2.0] - 2026-11-12\n\n" + strings.Replace(good, ": `Open`", "", 1) + "\n")
	if out, err := runScript(); err == nil || !strings.Contains(string(out), "the public name `Open` was added") {
		t.Fatalf("notes without a new public name passed: %v\n%s", err, out)
	}
	setChangelog("## [0.2.0] - 2026-11-12\n\n" + good + "\n")
	if out, err := runScript(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantLink := "Full changes: [v0.1.0...v0.2.0](https://github.com/bogworks/mash/compare/v0.1.0...v0.2.0)\n"
	if got := notes(); got != good+"\n"+wantLink || strings.Contains(got, "second change") || strings.Contains(got, "0.1.0] -") {
		t.Fatalf("notes:\n%s", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "dist", "SHA256SUMS")); string(got) != listing {
		t.Fatalf("the draft changed SHA256SUMS:\n%s", got)
	}

	// From 0.5.7: the page is docs/release-notes/0.5.7.md, not the change log section, and the entry is held to the
	// rubric before the draft exists.
	g("tag", "v0.5.7", "HEAD")
	run23 := func() ([]byte, error) {
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+ghBin+":"+path, "RUNNER_TEMP="+t.TempDir(), "GITHUB_REF_NAME=v0.5.7", "GITHUB_REPOSITORY=bogworks/mash")
		return cmd.CombinedOutput()
	}
	entry := "### Summary\n\n" + words + "\n\n### Upgrading\n\nNothing to do.\n\n### Added\n\n- Two. [#2](https://github.com/bogworks/mash/pull/2)\n\n" +
		"Known issues: 1, [the list](https://github.com/bogworks/mash/issues/9)\n" +
		"Links: [release notes](https://github.com/bogworks/mash/blob/v0.5.7/docs/release-notes/0.5.7.md), [compare](https://github.com/bogworks/mash/compare/v0.1.0...v0.5.7), [verify](https://github.com/bogworks/mash#verify-what-you-download)\n"
	pageText := "### Summary\n\n" + words + "\n\n### Why\n\nBecause of `Open`.\n\n### Upgrading\n\nNothing to do.\n"
	if err := os.MkdirAll(filepath.Join(dir, "docs", "release-notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	notesPath := filepath.Join(dir, "docs", "release-notes", "0.5.7.md")
	// A missing notes file stops the step even though the change log section is good.
	setChangelog("## [0.5.7] - 2026-11-22\n\n" + entry + "\n")
	if out, err := run23(); err == nil || !strings.Contains(string(out), "does not exist") {
		t.Fatalf("a missing notes file passed: %v\n%s", err, out)
	}
	if err := os.WriteFile(notesPath, []byte(pageText), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := run23(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := notes(); got != pageText+"\nFull changes: [v0.1.0...v0.5.7](https://github.com/bogworks/mash/compare/v0.1.0...v0.5.7)\n" || strings.Contains(got, "Known issues:") {
		t.Fatalf("the page is not the notes file with the compare link:\n%s", got)
	}
	// An entry that fails the rubric (here, no Known issues line) stops the step.
	setChangelog("## [0.5.7] - 2026-11-22\n\n" + strings.Replace(entry, "Known issues:", "Issues:", 1) + "\n")
	if out, err := run23(); err == nil || !strings.Contains(string(out), "rubric 10") {
		t.Fatalf("an entry that fails the rubric passed: %v\n%s", err, out)
	}
}

// releaseScripts are the two scripts the sums job copies into dist and every later job carries (ADR 0150).
var releaseScripts = []string{"install.sh", "mash-local-nats-setup.sh"}

// releaseCIAssets are the SBOMs and the build provenance the draft job attaches besides the binaries.
var releaseCIAssets = []string{"mash-darwin-arm64.cdx.json", "mash-linux-amd64.cdx.json", "mash-linux-arm64.cdx.json",
	"mashctl-darwin-arm64.cdx.json", "mashctl-linux-amd64.cdx.json", "mashctl-linux-arm64.cdx.json",
	"mash-mail-darwin-arm64.cdx.json", "mash-mail-linux-amd64.cdx.json", "mash-mail-linux-arm64.cdx.json", "mash.intoto.jsonl"}

// The attest job, and only it, holds the signing permissions (and no contents); it attests the nine binaries.
// jobNeeds normalises a job's `needs`, which YAML allows as a string or a list.
func jobNeeds(v any) []string {
	switch n := v.(type) {
	case string:
		return []string{n}
	case []any:
		var out []string
		for _, e := range n {
			out = append(out, fmt.Sprint(e))
		}
		return out
	}
	return nil
}

func TestRelease_attestJobAttestsBuildProvenance(t *testing.T) {
	w := load(t, "release.yml")
	have := map[string]bool{}
	for _, n := range jobNeeds(w.Jobs["draft"].Needs) {
		have[n] = true
	}
	if !have["build"] || !have["attest"] || !have["sums"] {
		t.Errorf("draft must need build, sums and attest, got %v", w.Jobs["draft"].Needs)
	}
	j := w.Jobs["attest"]
	for _, p := range []string{"id-token", "attestations"} {
		if j.Permissions[p] != "write" {
			t.Errorf("attest job must grant %s: write, got %q", p, j.Permissions[p])
		}
	}
	attest := regexp.MustCompile(`^actions/attest-build-provenance@[0-9a-f]{40}$`)
	found := false
	for _, st := range j.Steps {
		if attest.MatchString(st.Uses) {
			found = true
			// SHA256SUMS and the two scripts are subjects beside the nine binaries; the provenance bundle (made by this step) cannot be one.
			if got := strings.Fields(fmt.Sprint(st.With["subject-path"])); strings.Join(got, " ") != "dist/mash-linux-amd64 dist/mash-linux-arm64 dist/mash-darwin-arm64 dist/mashctl-linux-amd64 dist/mashctl-linux-arm64 dist/mashctl-darwin-arm64 dist/mash-mail-linux-amd64 dist/mash-mail-linux-arm64 dist/mash-mail-darwin-arm64 dist/install.sh dist/mash-local-nats-setup.sh dist/SHA256SUMS" {
				t.Errorf("attest subject-path = %q, want the nine binaries and the two scripts by name and dist/SHA256SUMS", st.With["subject-path"])
			}
			if strings.Contains(fmt.Sprint(st.With["subject-path"]), "*") {
				t.Errorf("attest subject-path must not glob (a stale file in dist would be attested): %q", st.With["subject-path"])
			}
		}
	}
	if !found {
		t.Error("attest job has no attest-build-provenance step pinned to a full commit")
	}
	// The attest job's permissions are exactly the three the in-job attestation needs (and only it holds contents: read
	// explicitly with them).
	if len(j.Permissions) != 3 || j.Permissions["contents"] != "read" {
		t.Errorf("attest job permissions = %v, want id-token: write, attestations: write, contents: read", j.Permissions)
	}
	// Least privilege: no other job and not the workflow gets the signing permissions. The two attest jobs sign.
	for _, p := range []string{"id-token", "attestations"} {
		if w.Permissions[p] != "" {
			t.Errorf("workflow-level %s permission must not be set", p)
		}
		for id, o := range w.Jobs {
			ok := id == "attest" || id == "attest-sbom"
			if !ok && o.Permissions[p] != "" {
				t.Errorf("job %s must not hold %s", id, p)
			}
		}
	}
}

// The runners are persistent, so a job that touches dist or provenance must empty them before its first step that does.
func TestRelease_everyJobTouchingDistStartsFromAnEmptyDist(t *testing.T) {
	w := load(t, "release.yml")
	touches := func(st step) bool {
		if strings.HasPrefix(st.Uses, "actions/checkout@") {
			return false
		}
		blob := st.Run + " " + fmt.Sprint(st.With) + " " + fmt.Sprint(st.Env)
		return strings.Contains(blob, "dist") || strings.Contains(blob, "provenance")
	}
	clean := func(st step) bool {
		return strings.Contains(st.Run, "rm -rf dist provenance") && strings.Contains(st.Run, "mkdir -p dist")
	}
	checked := 0
	for id, j := range w.Jobs {
		first := -1
		for i, st := range j.Steps {
			if touches(st) {
				first = i
				break
			}
		}
		if first < 0 {
			continue
		}
		checked++
		cleaned := false
		for _, st := range j.Steps[:first+1] {
			if clean(st) {
				cleaned = true
			}
		}
		if !cleaned {
			t.Errorf("job %s: no step running `rm -rf dist provenance` and `mkdir -p dist` at or before its first step that touches dist or provenance", id)
		}
	}
	if checked < 7 {
		t.Errorf("only %d jobs touch dist or provenance, want at least 7", checked)
	}
}

func TestRelease_draftScriptCreatesOnlyADraft(t *testing.T) {
	// The draft step pipes gh output through jq (draft-guard). CI has jq; a machine without it fails the script, not the
	// code under test (#1323). Outside CI that is a skip with its reason; in CI (CI is set) a missing jq still fails.
	if _, err := exec.LookPath("jq"); err != nil && os.Getenv("CI") == "" {
		t.Skip("jq is not installed; the draft script needs it (CI installs it)")
	}
	w := load(t, "release.yml")
	var script string
	for _, st := range w.Jobs["draft"].Steps {
		if strings.Contains(st.Run, "gh release create") {
			script = st.Run
		}
	}
	if script == "" {
		t.Fatal("no draft step")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"mash-linux-amd64", "SHA256SUMS", "RELEASE-NOTES.md"} {
		if err := os.WriteFile(filepath.Join(dir, "dist", n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "bin")
	log := filepath.Join(dir, "gh.log")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho \"$*\" >> "+log+"\n[ \"$1 $2\" = \"release list\" ] && echo '[]'\n[ \"$1 $2\" = \"release view\" ] && echo true\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	guard, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "draft-guard"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "draft-guard"), guard, 0o755); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, `scripts/draft-guard --after-create "$GITHUB_REF_NAME"`) {
		t.Fatalf("the draft step does not re-check order after creating:\n%s", script)
	}
	cmd := exec.Command("bash", "-e", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "GITHUB_REF_NAME=v0.1.0", "GH_TOKEN=x")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	b, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 || lines[1] != "release list --limit 200 --json tagName,isDraft" || !strings.HasPrefix(lines[0], "release create v0.1.0 ") || !strings.Contains(lines[0], " --draft ") || !strings.Contains(lines[0], "--verify-tag") ||
		strings.Contains(lines[0], "--draft=false") || strings.Contains(lines[0], "--latest") {
		t.Fatalf("gh was called as %q", lines)
	}
}

// ---- scripts/build-twice, run for real ----

func repoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func headOf(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func buildTwice(t *testing.T, ws, tool string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(filepath.Join(repoRoot(t), "scripts", "build-twice"), args...)
	cmd.Env = append(os.Environ(), "WORKSPACE="+ws)
	if tool != "" {
		cmd.Env = append(cmd.Env, "BUILDRELEASE="+tool)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestBuildTwice_buildsReproduciblyAndTheBinarySaysWhatItIs(t *testing.T) {
	root := repoRoot(t)
	x := headOf(t, root)
	out := filepath.Join(t.TempDir(), "out", "mash")
	got, err := buildTwice(t, root, "", "-", "-", "0.1.0", x, out)
	if err != nil {
		t.Fatalf("%v\n%s", err, got)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}  `).MatchString(got) {
		t.Fatalf("output %q", got)
	}
	line, err := exec.Command(out, "version").Output()
	if err != nil || strings.TrimSpace(string(line)) != "mash v0.1.0 ("+x[:7]+")" {
		t.Fatalf("%q %v", line, err)
	}
}

// The optional sixth argument names the program: mashctl is built from cmd/mashctl with the same recipe, reproducibly, and
// carries the stamped version (ADR 0148).
func TestBuildTwice_buildsMashctlWhenAsked(t *testing.T) {
	root := repoRoot(t)
	x := headOf(t, root)
	out := filepath.Join(t.TempDir(), "out", "mashctl-linux-amd64")
	got, err := buildTwice(t, root, "", "-", "-", "0.1.0", x, out, "mashctl")
	if err != nil {
		t.Fatalf("%v\n%s", err, got)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}  `).MatchString(got) {
		t.Fatalf("output %q", got)
	}
	line, err := exec.Command(out, "version").Output()
	if err != nil || !regexp.MustCompile(`^mashctl v0\.1\.0 \(\S+\)$`).MatchString(strings.TrimSpace(string(line))) {
		t.Fatalf("%q %v", line, err)
	}
	if _, err := buildTwice(t, root, "", "-", "-", "0.1.0", x, out, "mashd"); err == nil {
		t.Error("a program that is not released was built")
	}
}

// stub is a stand-in buildrelease: it writes the -out file with the given content and prints what it is told to.
func stub(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "buildrelease")
	if err := os.WriteFile(p, []byte("#!/bin/bash\nset -eu\nwhile [ $# -gt 0 ]; do case $1 in -out) out=$2; shift;; esac; shift; done\nmkdir -p \"$(dirname \"$out\")\"\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBuildTwice_refusesEmptyMalformedOrDifferingHashes(t *testing.T) {
	root := repoRoot(t)
	x := headOf(t, root)
	counter := filepath.Join(t.TempDir(), "n")
	cases := map[string]struct{ body, want string }{
		"empty output":     {`echo x > "$out"; echo ""`, "no valid sha256"},
		"a banner first":   {`echo x > "$out"; echo "building..."`, "no valid sha256"},
		"short hash":       {`echo x > "$out"; echo "abc123  $out"`, "no valid sha256"},
		"uppercase hash":   {`echo x > "$out"; echo "` + strings.Repeat("A", 64) + `  $out"`, "no valid sha256"},
		"differing hashes": {`n=$(cat ` + counter + ` 2>/dev/null || echo 0); n=$((n+1)); echo $n > ` + counter + `; echo x > "$out"; printf '%064d  %s\n' $n "$out"`, "not reproducible"},
	}
	for name, c := range cases {
		os.Remove(counter)
		out := filepath.Join(t.TempDir(), "mash")
		got, err := buildTwice(t, root, stub(t, c.body), "-", "-", "0.1.0", x, out)
		if err == nil || !strings.Contains(got, c.want) {
			t.Errorf("%s: err=%v output=%q (want a failure saying %q)", name, err, got, c.want)
		}
		if _, statErr := os.Stat(out); statErr == nil {
			t.Errorf("%s: an output file was published although the check failed", name)
		}
	}
}

// A pull request's candidate is a synthetic merge commit that no branch or tag points at: the clones must still get it.
func TestBuildTwice_buildsACommitNoBranchOrTagReaches(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	run := func(args ...string) string {
		t.Helper()
		out, err := testenv.RunGit(append([]string{"-C", ws, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := testenv.RunGit("init", "-q", "-b", "main", ws); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	run("commit", "-q", "--allow-empty", "-m", "base")
	tree := run("rev-parse", "HEAD^{tree}")
	base := run("rev-parse", "HEAD")
	merge := run("commit-tree", tree, "-p", base, "-m", "refs/pull/1/merge") // reachable from nothing
	if refs := run("for-each-ref", "--contains", merge); refs != "" {
		t.Fatalf("the test commit is reachable from %q", refs)
	}
	ok := stub(t, `echo x > "$out"; echo "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  $out"`)
	out := filepath.Join(t.TempDir(), "mash")
	if got, err := buildTwice(t, ws, ok, "-", "-", "0.0.0-ci", merge, out); err != nil {
		t.Fatalf("a commit that only HEAD-less refs reach could not be cloned: %v\n%s", err, got)
	}
	// And the script leaves no helper ref behind in the workspace.
	if refs := run("for-each-ref", "refs/ci"); refs != "" {
		t.Fatalf("refs left in the workspace: %s", refs)
	}
}

// The `test` jobs check out shallowly (actions/checkout's default): the tests and the script must work from there.
func TestBuildTwice_worksFromAShallowWorkspace(t *testing.T) {
	root := repoRoot(t)
	// Two commits of history, then a depth-1 clone of it: a shallow workspace like CI's.
	full := filepath.Join(t.TempDir(), "full")
	run := func(dir string, args ...string) string {
		t.Helper()
		out, err := testenv.RunGit(append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := testenv.RunGit("init", "-q", "-b", "main", full); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	run(full, "commit", "-q", "--allow-empty", "-m", "one")
	run(full, "commit", "-q", "--allow-empty", "-m", "two")
	ws := filepath.Join(t.TempDir(), "ws")
	if out, err := testenv.RunGit("clone", "-q", "--depth", "1", "file://"+full, ws); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if run(ws, "rev-parse", "--is-shallow-repository") != "true" {
		t.Fatal("the workspace is not shallow")
	}
	x := run(ws, "rev-parse", "HEAD")
	ok := stub(t, `echo x > "$out"; echo "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  $out"`)
	out := filepath.Join(t.TempDir(), "mash")
	if got, err := buildTwice(t, ws, ok, "-", "-", "0.1.0", x, out); err != nil {
		t.Fatalf("a shallow workspace could not be cloned from: %v\n%s", err, got)
	}
	_ = root
}

// A failed ref cleanup must not stop the temporary directories being removed.
func TestBuildTwice_cleansUpEvenWhenTheRefIsAlreadyGone(t *testing.T) {
	root := repoRoot(t)
	x := headOf(t, root)
	tmp := t.TempDir()
	// A tool that deletes the helper ref itself, so the script's own deletion fails.
	tool := stub(t, `case "$out" in *out-b*) for r in $(git -C `+root+` for-each-ref --format='%(refname)' refs/ci); do git -C `+root+` update-ref -d $r; done;; esac; echo x > "$out"; echo "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  $out"`)
	cmd := exec.Command(filepath.Join(root, "scripts", "build-twice"), "-", "-", "0.1.0", x, filepath.Join(tmp, "mash"))
	cmd.Env = append(os.Environ(), "WORKSPACE="+root, "BUILDRELEASE="+tool, "TMPDIR="+tmp)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	left, _ := filepath.Glob(filepath.Join(tmp, "tmp.*"))
	if len(left) != 0 {
		t.Fatalf("temporary directories left behind: %v", left)
	}
}

// ciOnlyJobs are ci.yml's jobs that the release gate does not require: changes (does a pull request touch code?) and
// pr-check (the one check a pull request's merge waits for), and conformance (the fast static slice a pull request's
// review starts on; it gates neither a merge nor a release).
// test (changed) is the push's early answer (ADR 0274): pr-check reads it on an ordinary push, and the release gate never does.
// test (linux, part i of 2) are the halves that test (linux) stands for.
// test (macos) gates neither a merge nor the tag but holds the publish (ADR 0245), and test (linux, eph) is advisory (ADR 0123); so is test (linux, eph) (ADR 0123): visible, but they gate neither a merge nor a release.
var ciOnlyJobs = []string{"full-tier", "test (changed)", "adr-numbers", "changes", "conformance", "docs-lint", "pr-check",
	"test (linux, part 1 of 2)", "test (linux, part 2 of 2)"}

// pr-check is the single check scripts/review-pr waits for before a review: it must run on every pull request (a
// docs-only one too, or its review waits forever), after every required job, and pass only if they did.
func TestCI_prCheckGatesOnEveryRequiredJob(t *testing.T) {
	w := load(t, "ci.yml")
	j, ok := w.Jobs["pr-check"]
	if !ok {
		t.Fatal("ci.yml has no pr-check job")
	}
	if j.Name != "" || j.If != "always()" || j.ContinueOnError != nil || len(j.Strategy.Matrix) != 0 {
		t.Fatalf("pr-check must be named pr-check, run always(), strictly and unmatrixed: %+v", j)
	}
	needs := fmt.Sprint(j.Needs)
	for _, n := range []string{"changes", "test", "test-policy", "test-changed", "reproducible"} {
		if !slices.Contains(jobNeeds(j.Needs), n) {
			t.Errorf("pr-check does not need %s: %v", n, j.Needs)
		}
	}
	on, _ := w.On.(map[string]any)
	pr, _ := on["pull_request"].(map[string]any)
	if _, ignores := pr["paths-ignore"]; ignores {
		t.Error("pull_request must not use paths-ignore: a docs-only pull request would get no pr-check")
	}
	push, _ := on["push"].(map[string]any)
	if _, ignores := push["paths-ignore"]; ignores {
		t.Error("push must not use paths-ignore: a workflow-level path filter can keep a required check from ever reporting (docs-only pushes skip at job level instead, and the release gate walks back to a tested commit)")
	}
	if strings.Contains(needs, "test-macos") {
		t.Errorf("pr-check needs test-macos, which never runs per change (ADR 0160): %v", j.Needs)
	}
	if _, ok := w.Jobs["test-macos"]; ok {
		t.Error("ci.yml has test-macos: macOS runs on tagged releases only (release.yml)")
	}
	if mj := load(t, "release.yml").Jobs["test-macos"]; mj.ContinueOnError != nil || mj.If != "${{ github.event_name == 'push' }}" || !strings.Contains(fmt.Sprint(mj.RunsOn), "rh-macos") {
		t.Errorf("release.yml test-macos must run on every tag push (not the dry run), on rh-macos, and never with continue-on-error: %+v", mj)
	}
	if got := load(t, "release.yml").Jobs["test-macos"].Env["CGO_ENABLED"]; got != "1" {
		t.Errorf("release.yml test-macos CGO_ENABLED = %q, want \"1\": the workflow default is 0 and go test -race needs cgo", got)
	}
	for jn, rj := range load(t, "release.yml").Jobs {
		if jn != "test-macos" && strings.Contains(fmt.Sprint(rj.Needs), "test-macos") {
			t.Errorf("release.yml job %s needs test-macos, which would let a macOS runner outage block the tag and the draft (ADR 0245: it holds only the publish)", jn)
		}
	}
	// A push to main skips the heavy jobs exactly when changes says its added paths are docs-only (code=false): the release gate
	// (internal/release/checks.go, CheckCIWalk) judges such a head by the newest tested commit under it.
	for jn, want := range map[string]string{"test": heavyIf, "test-policy": policyIf} {
		if tj := w.Jobs[jn]; tj.If != want {
			t.Errorf("the %s job must skip only on the changes output (code=false) and on an ordinary pull request push, never on a push to main: if %q", jn, tj.If)
		}
	}
}

// docs-lint is the one check a docs-only change needs: pr-check fails when it did not succeed, whatever the classifier said,
// and a docs-only change (every heavy job skipped) passes with it alone.
func TestCI_prCheckNeedsDocsLint(t *testing.T) {
	var script string
	for _, st := range load(t, "ci.yml").Jobs["pr-check"].Steps {
		if st.Run != "" {
			script = st.Run
		}
	}
	for _, c := range []struct {
		docs string
		ok   bool
	}{{"success", true}, {"failure", false}, {"cancelled", false}, {"skipped", false}, {"", false}} {
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "CHANGES=success", "CODE=false", "TEST=skipped", "POLICY=skipped", "CHANGED=skipped", "REPRO=skipped", "ADR=success", "DOCS="+c.docs)
		if out, err := cmd.CombinedOutput(); (err == nil) != c.ok {
			t.Errorf("docs-lint=%q: ok=%v, want %v (%s)", c.docs, err == nil, c.ok, out)
		}
	}
	if !slices.Contains(jobNeeds(load(t, "ci.yml").Jobs["pr-check"].Needs), "docs-lint") {
		t.Error("pr-check does not need docs-lint")
	}
}

// The pr-check verdict, run as written in ci.yml: success only when changes succeeded, adr-numbers passed, and test and
// reproducible each passed or were skipped because the pull request touches no code (changes said code=false). test-policy, held
// at its passing result here, has a table of its own (TestCI_prCheckPolicyVerdict), and so has test-changed
// (TestCI_prCheckChangedVerdict).
func TestCI_prCheckVerdict(t *testing.T) {
	var script string
	for _, st := range load(t, "ci.yml").Jobs["pr-check"].Steps {
		if st.Run != "" {
			script = st.Run
		}
	}
	if script == "" {
		t.Fatal("pr-check has no run step")
	}
	// What the script is told about the event: a push and a queue draft are told apart by these two, the draft by the guard of
	// runs-on, since a pull request's author controls the branch name.
	for _, st := range load(t, "ci.yml").Jobs["pr-check"].Steps {
		if st.Run == "" {
			continue
		}
		for k, want := range map[string]string{
			"EVENT": "${{ github.event_name }}",
			"DRAFT": "${{ startsWith(github.head_ref, 'mergify/merge-queue/') && github.event.pull_request.head.repo.full_name == github.repository && github.event.pull_request.user.login == 'mergify[bot]' }}",
		} {
			if st.Env[k] != want {
				t.Errorf("pr-check env %s = %q, want %q", k, st.Env[k], want)
			}
		}
	}
	for _, c := range []struct {
		code, test, repro, adr string
		ok                     bool
	}{
		{"true", "success", "success", "success", true},
		{"false", "skipped", "skipped", "success", true}, // docs-only: both heavy jobs skipped
		{"false", "success", "skipped", "success", true},
		{"true", "success", "skipped", "success", false}, // code changed but reproducible did not run (no event: not a pull request push)
		{"", "success", "skipped", "success", false},
		{"false", "skipped", "cancelled", "success", false},
		{"false", "cancelled", "skipped", "success", false},
		{"false", "failure", "skipped", "success", false},
		{"false", "skipped", "skipped", "failure", false}, // adr-numbers is never skipped
		{"false", "skipped", "success", "success", true},
		{"false", "success", "success", "success", true},
		{"true", "skipped", "success", "success", false}, // code changed but tests did not run
		{"true", "failure", "success", "success", false},
		{"true", "success", "failure", "success", false},
		{"false", "skipped", "failure", "success", false},
		{"true", "cancelled", "success", "success", false},
		{"", "skipped", "success", "success", false},     // the changes job failed: no answer
		{"true", "success", "success", "failure", false}, // the ADR numbers check failed
		{"false", "skipped", "success", "cancelled", false},
		{"true", "success", "success", "", false},
	} {
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "CHANGES=success", "CODE="+c.code, "TEST="+c.test, "POLICY=success", "CHANGED=success", "REPRO="+c.repro, "ADR="+c.adr, "DOCS=success")
		out, err := cmd.CombinedOutput()
		if (err == nil) != c.ok {
			t.Errorf("code=%q test=%s reproducible=%s: ok=%v, want %v (%s)", c.code, c.test, c.repro, err == nil, c.ok, out)
		}
	}
	// The heavy jobs run on a queue draft and a push only: skipped on an ordinary pull request push passes, anywhere else it fails.
	for _, c := range []struct {
		event, draft string
		ok           bool
	}{{"pull_request", "false", true}, {"pull_request", "true", false}, {"push", "false", false}, {"merge_group", "false", false}, {"", "", false}} {
		for _, skipped := range []string{"TEST", "POLICY", "REPRO"} {
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "CHANGES=success", "CODE=true", "TEST=success", "POLICY=success", "CHANGED=success", "REPRO=success", "ADR=success", "DOCS=success", "EVENT="+c.event, "DRAFT="+c.draft, skipped+"=skipped")
			if out, err := cmd.CombinedOutput(); (err == nil) != c.ok {
				t.Errorf("%s skipped, event=%q draft=%q: ok=%v, want %v (%s)", skipped, c.event, c.draft, err == nil, c.ok, out)
			}
		}
	}
	// All three heavy jobs skipped together, as an ordinary push has them.
	for event, draft := range map[string]string{"pull_request": "false", "push": "false"} {
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "CHANGES=success", "CODE=true", "TEST=skipped", "POLICY=skipped", "CHANGED=success", "REPRO=skipped", "ADR=success", "DOCS=success", "EVENT="+event, "DRAFT="+draft)
		if event == "push" {
			cmd.Env = append(cmd.Env, "CHANGED=skipped")
		}
		if out, err := cmd.CombinedOutput(); (err == nil) != (event == "pull_request") {
			t.Errorf("all heavy jobs skipped on %s: ok=%v (%s)", event, err == nil, out)
		}
	}
	// A changes job that did not succeed is no answer, whatever the other jobs did.
	for _, changes := range []string{"failure", "cancelled", "skipped", ""} {
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "CHANGES="+changes, "CODE=false", "TEST=skipped", "POLICY=skipped", "CHANGED=skipped", "REPRO=skipped", "ADR=success", "DOCS=success")
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Errorf("changes=%q passed pr-check (%s)", changes, out)
		}
	}
}

// pr-check waits for test (linux, policy) as it does for test (linux): run as written in ci.yml with every other job passing, it
// passes only when that job succeeded, or was skipped because changes said code=false. A failure, a cancellation, a skip while
// code changed and a skip with no answer from changes all fail it. Two skips with code changed pass: on an ordinary pull request
// push (ADR 0273), and when changes said policy=false.
func TestCI_prCheckPolicyVerdict(t *testing.T) {
	var verdict step
	for _, st := range load(t, "ci.yml").Jobs["pr-check"].Steps {
		if st.Run != "" {
			verdict = st
		}
	}
	// The script judges the job it names: its variables come from that job's result and from the changes job.
	for k, want := range map[string]string{
		"CHANGES": "${{ needs.changes.result }}",
		"CODE":    "${{ needs.changes.outputs.code }}",
		"TEST":    "${{ needs.test.result }}",
		"POLICY":  "${{ needs.test-policy.result }}",
		"REPRO":   "${{ needs.reproducible.result }}",

		"POLICY_CODE": "${{ needs.changes.outputs.policy }}",
	} {
		if verdict.Env[k] != want {
			t.Errorf("pr-check env %s = %q, want %q", k, verdict.Env[k], want)
		}
	}
	for _, c := range []struct {
		name, changes, code, policy string
		ok                          bool
		policyCode                  string
	}{
		{"succeeded", "success", "true", "success", true, ""},
		{"succeeded on a docs-only change", "success", "false", "success", true, ""},
		{"skipped on a docs-only change", "success", "false", "skipped", true, ""},
		{"failed", "success", "true", "failure", false, ""},
		{"failed on a docs-only change", "success", "false", "failure", false, ""},
		{"cancelled", "success", "true", "cancelled", false, ""},
		{"cancelled on a docs-only change", "success", "false", "cancelled", false, ""},
		{"skipped while code changed", "success", "true", "skipped", false, ""},
		{"skipped with no answer from changes", "success", "", "skipped", false, ""},
		{"skipped after changes failed", "failure", "", "skipped", false, ""},
		{"skipped after changes was cancelled", "cancelled", "", "skipped", false, ""},
		{"no result", "success", "true", "", false, ""},
		{"skipped with policy code changed", "success", "true", "skipped", false, "true"},
		{"skipped with no policy code changed", "success", "true", "skipped", true, "false"},
		{"skipped with policy=false but no code answer", "success", "", "skipped", false, "false"},
		{"skipped with policy=false after changes failed", "failure", "true", "skipped", false, "false"},
		{"failed with no policy code changed", "success", "true", "failure", false, "false"},
		{"cancelled with no policy code changed", "success", "true", "cancelled", false, "false"},
	} {
		for _, ev := range []struct{ event, draft string }{{"pull_request", "false"}, {"pull_request", "true"}, {"push", "false"}, {"merge_group", "false"}} {
			cmd := exec.Command("bash", "-c", verdict.Run)
			cmd.Env = append(os.Environ(), "CHANGES="+c.changes, "CODE="+c.code, "TEST=success", "POLICY="+c.policy, "CHANGED=success", "REPRO=success", "ADR=success", "DOCS=success", "EVENT="+ev.event, "DRAFT="+ev.draft, "POLICY_CODE="+c.policyCode)
			out, err := cmd.CombinedOutput()
			pushSkip := c.name == "skipped while code changed" || c.name == "skipped with policy code changed"
			want := c.ok || pushSkip && ev.event == "pull_request" && ev.draft == "false"
			if (err == nil) != want {
				t.Errorf("test-policy %s, event=%s draft=%s: ok=%v, want %v (%s)", c.name, ev.event, ev.draft, err == nil, want, out)
			}
			if err != nil && c.changes == "success" && !strings.Contains(string(out), "test-policy: "+c.policy+" (code changed:") {
				t.Errorf("test-policy %s, event=%s draft=%s: the failure does not name the job: %s", c.name, ev.event, ev.draft, out)
			}
		}
	}
}

// pr-check waits for test (changed) on an ordinary pull request push, where it must succeed when code changed (ADR 0274). A queue
// draft, a push to main and a merge group run the full suite instead, so its skip passes there, as it does on a docs-only change.
func TestCI_prCheckChangedVerdict(t *testing.T) {
	var verdict step
	for _, st := range load(t, "ci.yml").Jobs["pr-check"].Steps {
		if st.Run != "" {
			verdict = st
		}
	}
	if got := verdict.Env["CHANGED"]; got != "${{ needs.test-changed.result }}" {
		t.Fatalf("pr-check env CHANGED = %q", got)
	}
	for _, c := range []struct {
		code, changed string
		push, other   bool // passes on an ordinary pull request push; passes on a draft, on main and in a merge group
	}{
		{"true", "success", true, true},
		{"true", "skipped", false, true},
		{"true", "failure", false, false},
		{"true", "cancelled", false, false},
		{"true", "", false, false},
		{"false", "skipped", true, true},
		{"false", "failure", false, false},
		{"false", "cancelled", false, false},
		{"", "skipped", false, false},
	} {
		for _, ev := range []struct{ event, draft string }{{"pull_request", "false"}, {"pull_request", "true"}, {"push", "false"}, {"merge_group", "false"}} {
			push := ev.event == "pull_request" && ev.draft == "false"
			full := "success" // the three jobs of the full run, which an ordinary push skips
			if push || c.code == "false" {
				full = "skipped"
			}
			want := c.other
			if push {
				want = c.push
			}
			cmd := exec.Command("bash", "-c", verdict.Run)
			cmd.Env = append(os.Environ(), "CHANGES=success", "CODE="+c.code, "TEST="+full, "POLICY="+full, "CHANGED="+c.changed, "REPRO="+full, "ADR=success", "DOCS=success", "EVENT="+ev.event, "DRAFT="+ev.draft)
			out, err := cmd.CombinedOutput()
			if (err == nil) != want {
				t.Errorf("code=%q test-changed=%q, event=%s draft=%s: ok=%v, want %v (%s)", c.code, c.changed, ev.event, ev.draft, err == nil, want, out)
			}
			if err != nil && c.code != "" && !strings.Contains(string(out), "test-changed: "+c.changed+" (code changed:") {
				t.Errorf("code=%q test-changed=%q, event=%s draft=%s: the failure does not name the job: %s", c.code, c.changed, ev.event, ev.draft, out)
			}
		}
	}
}

// test (changed) runs on ordinary pull request pushes with code only, on a runner of the test pool, strictly, and under a name that
// is no required check's: the release gate reads checks by name, and this one covers a part of the suite.
func TestCI_testChangedJob(t *testing.T) {
	j := load(t, "ci.yml").Jobs["test-changed"]
	if want := "github.event_name == 'pull_request' && !(startsWith(github.head_ref, 'mergify/merge-queue/') && github.event.pull_request.head.repo.full_name == github.repository && github.event.pull_request.user.login == 'mergify[bot]') && needs.changes.outputs.code != 'false'"; j.If != want {
		t.Errorf("test-changed if = %q, want %q", j.If, want)
	}
	if j.Name != "test (changed)" || slices.Contains(RequiredChecks, j.Name) || j.ContinueOnError != nil || len(j.Strategy.Matrix) != 0 {
		t.Errorf("test-changed must run strictly and unmatrixed, under its own name and never a required check's: %+v", j)
	}
	if got := fmt.Sprint(j.RunsOn); got != "[self-hosted, rh-linux]" {
		t.Errorf("test-changed runs-on = %s", got)
	}
	if slices.Contains(jobNeeds(load(t, "ci.yml").Jobs["full-tier"].Needs), "test-changed") {
		t.Error("full-tier needs test-changed, which a queue draft never runs")
	}
	if j.Steps[0].With["fetch-depth"] != 0 {
		t.Errorf("test-changed needs the base revision: fetch-depth = %v", j.Steps[0].With["fetch-depth"])
	}
}

// test (changed) builds and vets the whole tree, the policy packages under their tag, then runs the checkout's
// scripts/ci-test-changed against the base, each step strictly. It never runs the full suite.
func TestCI_testChangedStepsBuildVetAndTest(t *testing.T) {
	var got []string
	for _, st := range load(t, "ci.yml").Jobs["test-changed"].Steps {
		if st.ContinueOnError != nil || st.If != "" {
			t.Errorf("step %q has if/continue-on-error: %q %v", st.Name, st.If, st.ContinueOnError)
		}
		if st.Uses == "./.github/actions/go-test" {
			t.Error("test-changed uses the go-test action: the full suite is the queue's")
		}
		if st.Run == "" || strings.Contains(st.Run, "ci-go-caches") {
			continue
		}
		got = append(got, strings.TrimSpace(st.Run))
		if strings.Contains(st.Run, "ci-test-changed") && st.Env["BASE"] != "${{ github.event.pull_request.base.sha }}" {
			t.Errorf("BASE = %q", st.Env["BASE"])
		}
	}
	want := []string{
		"go mod verify",
		"set -euo pipefail\ngo build ./...\ngo vet ./...\ngo vet -tags policy ./cmd/mashctl/ ./internal/policycheck/ ./internal/features/",
		`go run ./scripts/ci-test-changed "$BASE"`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("test-changed runs %q, want %q", got, want)
	}
}

// test (linux) is the one verdict on the two halves: that exact name, unmatrixed, no checkout, and its script passes for
// success only.
func TestCI_testVerdict(t *testing.T) {
	j := load(t, "ci.yml").Jobs["test"]
	if j.Name != "test (linux)" || len(j.Strategy.Matrix) != 0 || j.ContinueOnError != nil || j.TimeoutMinutes != 5 || !slices.Equal(jobNeeds(j.Needs), []string{"changes", "test-part"}) {
		t.Errorf("test: %+v", j)
	}
	if len(j.Steps) != 1 {
		t.Fatalf("test has %d steps, want one and no checkout", len(j.Steps))
	}
	st := j.Steps[0]
	if st.Uses != "" || st.If != "" || st.ContinueOnError != nil || st.Env["PARTS"] != "${{ needs.test-part.result }}" {
		t.Fatalf("test step: %+v", st)
	}
	for result, ok := range map[string]bool{"success": true, "failure": false, "cancelled": false, "skipped": false, "": false} {
		cmd := exec.Command("bash", "-c", st.Run)
		cmd.Env = append(os.Environ(), "PARTS="+result)
		if out, err := cmd.CombinedOutput(); (err == nil) != ok {
			t.Errorf("test-part %q: ok=%v, want %v (%s)", result, err == nil, ok, out)
		}
	}
}

// The shards test-part runs are exactly 1..n of the n in its shard input, and one failing does not cancel the other.
func TestCI_testPartRunsEveryShard(t *testing.T) {
	j := load(t, "ci.yml").Jobs["test-part"]
	if j.Strategy.FailFast == nil || *j.Strategy.FailFast || j.ContinueOnError != nil || j.TimeoutMinutes != 45 || len(j.Strategy.Matrix) != 1 {
		t.Errorf("test-part: %+v", j)
	}
	var input any
	for _, st := range j.Steps {
		if st.Uses == "./.github/actions/go-test" {
			input = st.With["shard"]
		}
	}
	if input != "${{ matrix.shard }}/2" {
		t.Errorf("shard input %v", input)
	}
	if got := fmt.Sprint(j.Strategy.Matrix["shard"]); got != "[1 2]" {
		t.Errorf("shards %s, want [1 2]", got)
	}
}

// The changes job, run as written in ci.yml against a stand-in git (whose `show` serves the real scripts/ci-changes as the base revision): a pull request
// touches code unless every changed file is documentation (workflows_docsonly_test.go has the full table); a push is classified by the
// paths it added, and one with no usable previous head counts as code.
func TestCI_changesClassifiesThePullRequest(t *testing.T) {
	var script string
	for _, st := range load(t, "ci.yml").Jobs["changes"].Steps {
		if st.Run != "" {
			script = st.Run
		}
	}
	if script == "" {
		t.Fatal("changes has no run step")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nif [ \"$1\" = show ]; then cat scripts/ci-changes; elif [ \"$1\" = rev-parse ]; then echo head; else printf '%s' \"$FILES\"; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		event, files, want string
	}{
		{"pull_request", "docs/a.md\nREADME.md", "false"},
		{"pull_request", "docs/a.md\ncmd/mash/cli.go", "true"},
		{"pull_request", "internal/x.go", "true"},
		{"pull_request", ".github/workflows/ci.yml", "true"},
		{"pull_request", "docs/plans/p.txt", "false"},
		{"pull_request", "", "true"},   // nothing to compare: run the tests
		{"push", "README.md", "false"}, // a docs-only push to main skips the heavy jobs
		{"push", "docs/a.md\ncmd/mash/cli.go", "true"},
		{"push", ".github/workflows/ci.yml", "true"},
		{"push", "", "true"},                    // nothing to compare
		{"push:no-before", "README.md", "true"}, // no usable previous head (a new branch)
	} {
		out := filepath.Join(t.TempDir(), "out")
		cmd := exec.Command("bash", "-c", script)
		cmd.Dir = "../.." // the step runs scripts/ci-changes from the repository root
		event, before := c.event, "1111111111111111111111111111111111111111"
		if event == "push:no-before" {
			event, before = "push", "0000000000000000000000000000000000000000"
		}
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "EVENT="+event, "PR_HEAD=head", "BEFORE="+before, "HEAD_REF=feature/x", "FILES="+c.files, "GITHUB_OUTPUT="+out, "RUNNER_TEMP="+t.TempDir())
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %q: %v %s", c.event, c.files, err, b)
		}
		got, _ := os.ReadFile(out)
		if first, _, _ := strings.Cut(string(got), "\n"); first != "code="+c.want {
			t.Errorf("%s %q: %q, want code=%s", c.event, c.files, got, c.want)
		}
	}
}

// adr-lint executes nothing from the pull request (the checker is built from the base commit), so it runs on the
// repository's self-hosted runners, labelled self-hosted and rh-gate. Fork pull requests are not skipped: they run there
// once a person approves them. Its runs-on is exactly that list and the trigger is pull_request (ADR 0223).
func TestADRLint_selfHostedRunner(t *testing.T) {
	wf := load(t, "adr-lint.yml")
	if r := string(wf.Jobs["adr-lint"].RunsOn); r != "[self-hosted, rh-gate]" {
		t.Errorf("adr-lint runs-on = %q, want [self-hosted, rh-gate]", r)
	}
	on, _ := wf.On.(map[string]any)
	prt, ok := on["pull_request"].(map[string]any)
	if !ok {
		t.Fatalf("adr-lint must trigger on pull_request, got %v", wf.On)
	}
	types := fmt.Sprint(prt["types"])
	for _, want := range []string{"labeled", "unlabeled"} {
		if !strings.Contains(types, want) {
			t.Errorf("adr-lint pull_request types lack %s: %s", want, types)
		}
	}
	for _, st := range wf.Jobs["adr-lint"].Steps {
		if strings.Contains(st.Run, "git -C \"$GITHUB_WORKSPACE/pr\" diff --no-renames") &&
			!strings.Contains(st.Run, "# --no-renames:") {
			t.Errorf("the --no-renames comment must sit in the step that runs git diff:\n%s", st.Run)
		}
		if strings.Contains(st.Run, "fetch --no-tags") && strings.Contains(st.Run, "--no-renames:") {
			t.Errorf("the --no-renames comment is on the fetch step, not the diff step:\n%s", st.Run)
		}
	}
}

// A synchronize, reopened or opened run must not honour decision-confirmed (label-reset removes it, in a run that
// triggers nothing new), so the label counts only from a labeled run on the current head. The workflow runs on labeled and
// unlabeled, passes the event action to the checker, and reads the labels live, failing on an API error.
func TestADRLint_confirmationNeedsALabeledRun(t *testing.T) {
	wf := load(t, "adr-lint.yml")
	on, _ := wf.On.(map[string]any)
	prt, _ := on["pull_request"].(map[string]any)
	types := fmt.Sprint(prt["types"])
	for _, want := range []string{"labeled", "unlabeled", "synchronize", "reopened", "opened"} {
		if !strings.Contains(types, want) {
			t.Errorf("adr-lint must trigger on pull_request %s, got %s", want, types)
		}
	}
	var st *step
	for i, s := range wf.Jobs["adr-lint"].Steps {
		if strings.Contains(s.Run, "adrlint\" pr ") {
			st = &wf.Jobs["adr-lint"].Steps[i]
		}
	}
	if st == nil {
		t.Fatal("no step runs adrlint pr")
	}
	if st.Env["PR_ACTION"] != "${{ github.event.action }}" {
		t.Errorf("the event action must reach the checker as PR_ACTION, got %q", st.Env["PR_ACTION"])
	}
	if st.Env["PR_KEEP"] != "${{ steps.keep.outputs.keep }}" {
		t.Errorf("the keep-label verdict must reach the checker as PR_KEEP, got %q", st.Env["PR_KEEP"])
	}
	if !strings.Contains(st.Run, "gh pr view") || !strings.Contains(st.Run, "--json labels") || !strings.Contains(st.Run, "PR_LABELS=") {
		t.Errorf("the labels must be read live with gh pr view --json labels:\n%s", st.Run)
	}
	if strings.Contains(fmt.Sprint(st.Env), "pull_request.labels") {
		t.Errorf("the labels must not come from the event payload snapshot: %v", st.Env)
	}
	if !strings.Contains(st.Run, "set -euo pipefail") {
		t.Error("an API error must fail the step")
	}
}

// label-reset runs from the base branch and executes nothing from the pull request; like every job it runs on the
// self-hosted labels (ADR 0079) and names no GitHub-hosted runner: its runs-on is exactly [self-hosted, rh-gate].
func TestLabelReset_noHostedRunner(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/label-reset.yml")
	if err != nil {
		t.Fatal(err)
	}
	for n, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if hostedRunnerRE.MatchString(line) {
			t.Errorf("label-reset.yml:%d names a GitHub-hosted runner: %s", n+1, line)
		}
	}
	if r := strings.TrimSpace(string(load(t, "label-reset.yml").Jobs["label-reset"].RunsOn)); r != "[self-hosted, rh-gate]" {
		t.Errorf("label-reset runs-on = %q, want [self-hosted, rh-gate]", r)
	}
}

var hostedRunnerRE = regexp.MustCompile(`(ubuntu|macos|windows)-`)

// A draft left behind stops the next draft before anything is built: the guard job runs scripts/draft-guard, and it is
// the only jobs that get contents: write are guard and draft; attest holds the signing permissions with contents: read (the workflow default).
func TestRelease_guardRefusesOlderDraftsAndHoldsWriteOnlyThere(t *testing.T) {
	w := load(t, "release.yml")
	var run string
	for _, st := range w.Jobs["guard"].Steps {
		run += st.Run + "\n"
	}
	if !strings.Contains(run, "scripts/draft-guard") {
		t.Errorf("the guard job does not call scripts/draft-guard:\n%s", run)
	}
	if w.Permissions["contents"] != "read" || len(w.Permissions) != 1 {
		t.Errorf("workflow permissions must stay contents: read, got %v", w.Permissions)
	}
	for id, j := range w.Jobs {
		switch id {
		case "guard", "draft":
			if j.Permissions["contents"] != "write" || len(j.Permissions) != 1 {
				t.Errorf("job %s permissions = %v, want contents: write only", id, j.Permissions)
			}
		case "attest":
			if j.Permissions["id-token"] != "write" || j.Permissions["attestations"] != "write" || j.Permissions["contents"] != "read" || len(j.Permissions) != 3 {
				t.Errorf("job attest permissions = %v, want exactly id-token: write, attestations: write, contents: read", j.Permissions)
			}
		case "attest-sbom":
			if j.Permissions["id-token"] != "write" || j.Permissions["attestations"] != "write" || len(j.Permissions) != 2 {
				t.Errorf("job %s permissions = %v, want id-token: write and attestations: write only", id, j.Permissions)
			}
		case "sbom", "sums", "dry-run-verify", "dry-run-notes":
			if j.Permissions["contents"] != "read" || len(j.Permissions) != 1 {
				t.Errorf("job %s permissions = %v, want contents: read only", id, j.Permissions)
			}
		default:
			if len(j.Permissions) != 0 {
				t.Errorf("job %s must not widen permissions: %v", id, j.Permissions)
			}
		}
	}
}

// conformance is the fast static slice a pull request's review starts on. It is advisory: it gates neither a merge
// (not in pr-check's needs, not a Mergify condition) nor a release, and it never runs on a merge queue's branches.
func TestCI_conformanceIsAdvisory(t *testing.T) {
	w := load(t, "ci.yml")
	j, ok := w.Jobs["conformance"]
	if !ok {
		t.Fatal("ci.yml has no conformance job")
	}
	for _, want := range []string{"github.event_name == 'pull_request'", "!startsWith(github.head_ref, 'mergify/')"} {
		if !strings.Contains(j.If, want) {
			t.Errorf("conformance if %q lacks %q", j.If, want)
		}
	}
	if got := runsOnKey(j.RunsOn); got != linuxLabels {
		t.Errorf("conformance runs-on %s; want %s", got, linuxLabels)
	}
	if needs := fmt.Sprint(w.Jobs["pr-check"].Needs); strings.Contains(needs, "conformance") {
		t.Errorf("pr-check needs conformance, which would make it gate a merge: %v", needs)
	}
	for _, c := range RequiredChecks {
		if c == "conformance" {
			t.Error("conformance is in RequiredChecks, which would make it gate a release")
		}
	}
	m, err := os.ReadFile("../../.mergify.yml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(m), "conformance") {
		t.Error(".mergify.yml names conformance; it must not be a queue or merge condition")
	}
	var runs strings.Builder
	for _, s := range j.Steps {
		runs.WriteString(s.Run + "\n")
	}
	for _, want := range []string{"go build ./...", "go vet ./...", "gofmt -l", "go mod tidy -diff", "staticcheck"} {
		if !strings.Contains(runs.String(), want) {
			t.Errorf("conformance has no step running %q", want)
		}
	}
}

func TestRelease_notesComeFromThePublishedReleaseNotGitDescribe(t *testing.T) {
	w := load(t, "release.yml")
	var run string
	for _, st := range w.Jobs["draft"].Steps {
		run += st.Run + "\n"
	}
	if strings.Contains(run, "git describe") {
		t.Errorf("the draft job still uses git describe:\n%s", run)
	}
	if !strings.Contains(run, "scripts/notes-base") {
		t.Errorf("the draft job does not call scripts/notes-base:\n%s", run)
	}
}

// adr-lint judges a pull request with a checker built from the base branch; the pull request's own tree is data only.
func TestADRLint_runsTheBaseBranchsCheckerOnThePullRequestsTree(t *testing.T) {
	j := load(t, "adr-lint.yml").Jobs["adr-lint"]
	var trusted, pr, goStep *step
	var runs string
	for i := range j.Steps {
		st := &j.Steps[i]
		runs += st.Run + "\n"
		switch {
		case strings.HasPrefix(st.Uses, "actions/checkout@") && st.With["path"] == "trusted":
			trusted = st
		case strings.HasPrefix(st.Uses, "actions/checkout@") && st.With["path"] == "pr":
			pr = st
		case strings.HasPrefix(st.Uses, "actions/setup-go@"):
			goStep = st
		}
		if st.Uses != "" && strings.HasPrefix(st.Uses, "actions/checkout@") && st.With["persist-credentials"] != false {
			t.Errorf("checkout %v keeps credentials", st.With["path"])
		}
	}
	if trusted == nil || pr == nil || goStep == nil {
		t.Fatalf("need a trusted/ checkout, a pr/ checkout and setup-go: %v %v %v", trusted, pr, goStep)
	}
	if trusted.With["ref"] != "${{ github.event.pull_request.base.sha }}" {
		t.Errorf("trusted/ ref = %v, want the base sha", trusted.With["ref"])
	}
	if pr.With["ref"] != "${{ github.event.pull_request.head.sha }}" || pr.With["repository"] != "${{ github.event.pull_request.head.repo.full_name }}" {
		t.Errorf("pr/ must be the head sha of the head repo, got %v of %v", pr.With["ref"], pr.With["repository"])
	}
	// pull_request, never pull_request_target (blocked by GitHub since 2 Dec 2026, ADR 0223): the PR runs its own copy of
	// this workflow; the checker is still built from the base commit and the PR is data only.
	wf := load(t, "adr-lint.yml")
	on, _ := wf.On.(map[string]any)
	if _, ok := on["pull_request"]; !ok || len(on) != 1 {
		t.Errorf("adr-lint must trigger on pull_request only, got %v", wf.On)
	}
	// checks: read is for rule A, the old head's label-reset check run (ADR 0178); no scope writes anything.
	if len(wf.Permissions) != 2 || wf.Permissions["contents"] != "read" || wf.Permissions["checks"] != "read" || len(j.Permissions) != 0 {
		t.Errorf("permissions must be exactly contents: read and checks: read, got %v / job %v", wf.Permissions, j.Permissions)
	}
	for _, st := range j.Steps {
		if st.WorkingDirectory == "pr" || strings.HasPrefix(st.WorkingDirectory, "pr/") {
			t.Errorf("step %q runs in the pull request tree", st.Name)
		}
	}
	if goStep.With["go-version-file"] != "trusted/go.mod" {
		t.Errorf("go-version-file = %v, want trusted/go.mod", goStep.With["go-version-file"])
	}
	for _, bad := range []string{"go run", "go build ./pr", "cd pr", "./pr/", "pr/scripts", "source pr/", "bash pr/"} {
		if strings.Contains(runs, bad) {
			t.Errorf("a step runs code from the pull request tree (%q):\n%s", bad, runs)
		}
	}
	if !strings.Contains(runs, `"$RUNNER_TEMP/adrlint" docs --root "$GITHUB_WORKSPACE/pr"`) ||
		!strings.Contains(runs, `"$RUNNER_TEMP/adrlint" pr --root "$GITHUB_WORKSPACE/pr"`) {
		t.Errorf("both modes must run the base-built checker with --root pr:\n%s", runs)
	}
	for _, st := range j.Steps {
		if strings.Contains(st.Run, "github.event") {
			t.Errorf("step %q puts event data in the script text", st.Name)
		}
	}
}

// cyclonedxGomod is the runners' pinned SBOM tool, and cyclonedxGomodVersion the one version the release accepts.
const (
	cyclonedxGomod        = "/opt/ci-tools/bin/cyclonedx-gomod"
	cyclonedxGomodVersion = "v1.9.0"
	// cyclonedxGomodSHA256 is the vendor's v1.9.0 linux amd64 binary.
	cyclonedxGomodSHA256 = "64440820e5d881ec20bc7b9937fdc9bd67d15ba4637b2e7959a8f31dd12c5b21"
)

func matrixTargets(t *testing.T, j job) []string {
	t.Helper()
	inc, _ := j.Strategy.Matrix["include"].([]any)
	var got []string
	for _, e := range inc {
		m := e.(map[string]any)
		got = append(got, fmt.Sprintf("%v/%v", m["goos"], m["goarch"]))
	}
	sort.Strings(got)
	return got
}

func allTargets() []string {
	var want []string
	for _, tg := range Targets {
		want = append(want, tg.GOOS+"/"+tg.GOARCH)
	}
	sort.Strings(want)
	return want
}

// The sbom job makes one CycloneDX 1.5 SBOM per binary from the built binary, with the pinned tool, and may only read.
func TestRelease_sbomJobMakesAPinnedCycloneDXSBOMPerBinary(t *testing.T) {
	j := load(t, "release.yml").Jobs["sbom"]
	if strings.Join(jobNeeds(j.Needs), ",") != "build" {
		t.Errorf("sbom needs %v, want build", j.Needs)
	}
	if got := matrixTargets(t, j); strings.Join(got, ",") != strings.Join(allTargets(), ",") {
		t.Errorf("sbom matrix %v, want the three targets", got)
	}
	var run string
	var uploads []string
	var sbomEnv map[string]string
	for _, st := range j.Steps {
		run += st.Run + "\n"
		if strings.Contains(st.Run, `"$CDX" bin `) {
			sbomEnv = st.Env
		}
		if strings.HasPrefix(st.Uses, "actions/setup-go@") {
			t.Errorf("the sbom job has a setup-go step; it uses the runners' pinned tool and builds nothing")
		}
		if strings.HasPrefix(st.Uses, "actions/upload-artifact@") {
			uploads = append(uploads, fmt.Sprint(st.With["name"], " ", st.With["path"]))
		}
	}
	if sbomEnv["CDX"] != cyclonedxGomod || sbomEnv["CDX_WANT"] != cyclonedxGomodVersion {
		t.Errorf("the SBOM step env has CDX=%q CDX_WANT=%q, want %q and %q", sbomEnv["CDX"], sbomEnv["CDX_WANT"], cyclonedxGomod, cyclonedxGomodVersion)
	}
	if sbomEnv["CDX_SHA256"] != cyclonedxGomodSHA256 {
		t.Errorf("the SBOM step env has CDX_SHA256=%q, want %q", sbomEnv["CDX_SHA256"], cyclonedxGomodSHA256)
	}
	// The ::error:: messages may say the workflow does not fall back to go install; no other line may run it.
	for _, line := range strings.Split(run, "\n") {
		if strings.Contains(line, "::error::") {
			continue
		}
		for _, bad := range []string{"go install", "cyclonedx-gomod@"} {
			if strings.Contains(line, bad) {
				t.Errorf("the SBOM step runs %q; the tool is the runners' pinned copy, never installed here:\n%s", bad, run)
			}
		}
	}
	if strings.Contains(run, "cyclonedx-gomod@") {
		t.Errorf("the SBOM step names a versioned module path:\n%s", run)
	}
	for _, must := range []string{
		"[ ! -x \"$CDX\" ]", `sha256sum "$CDX"`, `[ "$got" != "$CDX_SHA256" ]`, "\"$CDX\" version", "\"$CDX_WANT\"", "\"$CDX\" bin ",
	} {
		if !strings.Contains(run, must) {
			t.Errorf("the SBOM step lacks %q:\n%s", must, run)
		}
	}
	// Each guard ends in exit 1: a missing tool, a wrong digest and a wrong version each stop the job.
	if !regexp.MustCompile(`(?s)\[ ! -x "\$CDX" \].*?exit 1.*?sha256sum "\$CDX".*?"\$CDX_SHA256".*?exit 1.*?"\$CDX" version.*?"\$CDX_WANT".*?exit 1.*?"\$CDX" bin `).MatchString(run) {
		t.Errorf("the SBOM step must check the tool is executable, its sha256 and its version, each exiting 1, before running it:\n%s", run)
	}
	for _, must := range []string{" bin ", "-json", "-output-version 1.5", `"dist/$name.cdx.json" "dist/$name"`, "set -euo pipefail"} {
		if !strings.Contains(run, must) {
			t.Errorf("the SBOM step lacks %q:\n%s", must, run)
		}
	}
	if want := "sbom-${{ matrix.goos }}-${{ matrix.goarch }} dist/mash-${{ matrix.goos }}-${{ matrix.goarch }}.cdx.json," +
		"sbom-mashctl-${{ matrix.goos }}-${{ matrix.goarch }} dist/mashctl-${{ matrix.goos }}-${{ matrix.goarch }}.cdx.json," +
		"sbom-mash-mail-${{ matrix.goos }}-${{ matrix.goarch }} dist/mash-mail-${{ matrix.goos }}-${{ matrix.goarch }}.cdx.json"; strings.Join(uploads, ",") != want {
		t.Errorf("sbom uploads: %v, want %s", uploads, want)
	}
}

// attest-sbom attests each SBOM with its binary as the subject, through actions/attest-sbom pinned to a commit.
func TestRelease_attestSBOMJobAttestsEachBinarysSBOM(t *testing.T) {
	j := load(t, "release.yml").Jobs["attest-sbom"]
	if strings.Join(jobNeeds(j.Needs), ",") != "sbom" {
		t.Errorf("attest-sbom needs %v, want sbom", j.Needs)
	}
	if got := matrixTargets(t, j); strings.Join(got, ",") != strings.Join(allTargets(), ",") {
		t.Errorf("attest-sbom matrix %v, want the three targets", got)
	}
	pin := regexp.MustCompile(`^actions/attest-sbom@[0-9a-f]{40}$`)
	found := 0
	for _, st := range j.Steps {
		if pin.MatchString(st.Uses) {
			found++
			if found > len(Programs) {
				break
			}
			p := Programs[found-1] // the order of Programs: mash, mashctl, mash-mail
			if st.With["subject-path"] != "dist/"+p+"-${{ matrix.goos }}-${{ matrix.goarch }}" ||
				st.With["sbom-path"] != "dist/"+p+"-${{ matrix.goos }}-${{ matrix.goarch }}.cdx.json" {
				t.Errorf("attest-sbom with: %v", st.With)
			}
		}
	}
	if found != len(Programs) {
		t.Errorf("attest-sbom has %d actions/attest-sbom steps pinned to a full commit, want %d (one per program)", found, len(Programs))
	}
}

// The provenance is made in-job on the self-hosted runner: the attest job downloads the build artifacts only (mash-<os>-*, mashctl-* and mash-mail-*, never
// an SBOM or provenance artifact), attests the nine binaries, and keeps the Sigstore bundle as mash.intoto.jsonl in a
// `provenance` artifact the draft and dry-run jobs download. The keep step, run for real, refuses anything but nine binaries.
func TestRelease_attestJobKeepsTheBundleAsTheProvenanceAsset(t *testing.T) {
	w := load(t, "release.yml")
	j := w.Jobs["attest"]
	if n := jobNeeds(j.Needs); len(n) != 2 || !(n[0] == "build" && n[1] == "sums" || n[0] == "sums" && n[1] == "build") {
		t.Errorf("attest needs %v, want build and sums (SHA256SUMS is made before it is attested)", j.Needs)
	}
	gotSums, gotScripts := false, false
	for _, st := range j.Steps {
		if !strings.HasPrefix(st.Uses, "actions/download-artifact@") {
			continue
		}
		if st.With["name"] == "sums" {
			gotSums = true
		} else if st.With["name"] == "release-scripts" {
			gotScripts = true
		} else if !slices.Contains(binaryPatterns, fmt.Sprint(st.With["pattern"])) {
			t.Errorf("attest downloads %v, not just the binaries (patterns %v) the release-scripts artifact and the sums artifact", st.With, binaryPatterns)
		}
	}
	if !gotSums {
		t.Error("attest does not download the sums artifact")
	}
	if !gotScripts {
		t.Error("attest does not download the release-scripts artifact (the two scripts are attested subjects)")
	}
	var script, bundleEnv string
	var attestID string
	uploaded := false
	for _, st := range j.Steps {
		if strings.HasPrefix(st.Uses, "actions/attest-build-provenance@") {
			attestID = st.ID
		}
		if strings.Contains(st.Run, "mash.intoto.jsonl") {
			script, bundleEnv = st.Run, st.Env["BUNDLE"]
		}
		if strings.HasPrefix(st.Uses, "actions/upload-artifact@") && st.With["name"] == "provenance" && st.With["path"] == "provenance/mash.intoto.jsonl" {
			uploaded = true
		}
	}
	if attestID == "" || bundleEnv != "${{ steps."+attestID+".outputs.bundle-path }}" {
		t.Errorf("the keep step reads the bundle from %q, want the attest step's bundle-path output (step id %q)", bundleEnv, attestID)
	}
	if !uploaded {
		t.Error("attest does not upload provenance/mash.intoto.jsonl as the provenance artifact")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(dir, "bundle.jsonl")
	run := func() error {
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "BUNDLE="+bundle)
		_, err := cmd.CombinedOutput()
		return err
	}
	if err := os.WriteFile(bundle, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"mash-darwin-arm64", "mash-linux-amd64", "mashctl-darwin-arm64", "mashctl-linux-amd64", "mashctl-linux-arm64",
		"mash-mail-darwin-arm64", "mash-mail-linux-amd64", "mash-mail-linux-arm64", "SHA256SUMS", "install.sh", "mash-local-nats-setup.sh"} {
		if err := os.WriteFile(filepath.Join(dir, "dist", n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if run() == nil {
		t.Error("eleven binaries, the scripts and SHA256SUMS were attested")
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "mash-linux-arm64"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatalf("nine binaries, two scripts, SHA256SUMS and a bundle: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "provenance", "mash.intoto.jsonl")); err != nil || string(b) != "{}\n" {
		t.Errorf("provenance/mash.intoto.jsonl = %q, %v", b, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "mash-linux-arm64.cdx.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if run() == nil {
		t.Error("an extra file in dist was attested")
	}
	os.Remove(filepath.Join(dir, "dist", "mash-linux-arm64.cdx.json"))
	os.Remove(filepath.Join(dir, "dist", "install.sh"))
	if run() == nil {
		t.Error("a dist without install.sh was attested")
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "install.sh"), []byte("install.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "dist", "SHA256SUMS"))
	if run() == nil {
		t.Error("nine binaries without SHA256SUMS were attested")
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "SHA256SUMS"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundle, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if run() == nil {
		t.Error("an empty bundle was kept")
	}
}

// No workflow calls the SLSA generator or any other reusable workflow of another repository: the release provenance is
// the attest job's in-job attestation (ADR 0079).
func TestRelease_noSLSAGeneratorAndNoGeneratorJobs(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"slsa-github-generator", "slsa-verifier", "SLSA_GENERATOR", "generator-pin", "base64-subjects"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("release.yml still mentions %q", banned)
		}
	}
	w := load(t, "release.yml")
	for _, jn := range []string{"provenance", "hashes", "generator-pin"} {
		if _, ok := w.Jobs[jn]; ok {
			t.Errorf("release.yml still has the %s job", jn)
		}
	}
}

// The sums job lists every asset but the provenance bundle (which cannot list itself); the draft attaches every asset and
// attaches SHA256SUMS as the sums job made it; only the two attest jobs hold id-token.
func TestRelease_draftCarriesAndSumsTheSBOMsAndProvenance(t *testing.T) {
	w := load(t, "release.yml")
	var sums, create string
	for _, st := range w.Jobs["sums"].Steps {
		if strings.Contains(st.Run, "sha256sum") {
			sums = st.Run
		}
	}
	for _, st := range w.Jobs["draft"].Steps {
		if strings.Contains(st.Run, "gh release create") {
			create = st.Run
		}
		if strings.Contains(st.Run, "sha256sum") && strings.Contains(st.Run, "> SHA256SUMS") {
			t.Errorf("the draft step %q makes SHA256SUMS: it must attach the attested one unchanged", st.Name)
		}
	}
	names := append([]string{"mash-darwin-arm64", "mash-linux-amd64", "mash-linux-arm64",
		"mashctl-darwin-arm64", "mashctl-linux-amd64", "mashctl-linux-arm64",
		"mash-mail-darwin-arm64", "mash-mail-linux-amd64", "mash-mail-linux-arm64"}, releaseCIAssets...)
	for _, n := range names {
		if !strings.Contains(create, "dist/"+n) {
			t.Errorf("the draft does not attach %s:\n%s", n, create)
		}
		if n == "mash.intoto.jsonl" {
			if strings.Contains(sums, n) {
				t.Errorf("SHA256SUMS lists %s, the provenance bundle that cannot list itself:\n%s", n, sums)
			}
		} else if !strings.Contains(sums, n) {
			t.Errorf("SHA256SUMS does not list %s:\n%s", n, sums)
		}
	}
	if !strings.Contains(create, "dist/SHA256SUMS") {
		t.Errorf("the draft does not attach SHA256SUMS:\n%s", create)
	}
	for id, j := range w.Jobs {
		if j.Permissions["id-token"] != "" && id != "attest" && id != "attest-sbom" {
			t.Errorf("job %s holds id-token", id)
		}
	}
	if w.Jobs["draft"].Permissions["contents"] != "write" || len(w.Jobs["draft"].Permissions) != 1 {
		t.Errorf("draft permissions: %v", w.Jobs["draft"].Permissions)
	}
}

// The sums job, run for real: it downloads the nine binaries and the nine SBOMs, writes
// SHA256SUMS in the documented order without the provenance bundle, and uploads it as the `sums` artifact.
func TestRelease_sumsJobListsEveryAssetButTheBundleAndUploadsIt(t *testing.T) {
	w := load(t, "release.yml")
	j, ok := w.Jobs["sums"]
	if !ok {
		t.Fatal("release.yml has no sums job")
	}
	var script, copyStep string
	patterns, uploaded, checkout, scriptsUploaded := map[string]bool{}, false, false, false
	for _, st := range j.Steps {
		if strings.Contains(st.Run, "cp scripts/install.sh scripts/mash-local-nats-setup.sh dist/") {
			copyStep = st.Run
		}
		if strings.HasPrefix(st.Uses, "actions/upload-artifact@") && st.With["name"] == "release-scripts" &&
			strings.Fields(fmt.Sprint(st.With["path"]))[0] == "dist/install.sh" && strings.Contains(fmt.Sprint(st.With["path"]), "dist/mash-local-nats-setup.sh") {
			scriptsUploaded = true
		}
		if strings.HasPrefix(st.Uses, "actions/checkout@") {
			checkout = true
		}
		if strings.HasPrefix(st.Uses, "actions/download-artifact@") {
			patterns[fmt.Sprint(st.With["pattern"])] = true
		}
		if strings.HasPrefix(st.Uses, "actions/upload-artifact@") && st.With["name"] == "sums" && st.With["path"] == "dist/SHA256SUMS" {
			uploaded = true
		}
		if strings.Contains(st.Run, "sha256sum") {
			script = st.Run
		}
	}
	if !checkout || !patterns["mash-[dl]*"] || !patterns["mashctl-*"] || !patterns["mash-mail-*"] || !patterns["sbom-*"] || !uploaded || len(patterns) != 4 {
		t.Errorf("sums job: checkout=%v downloads=%v uploaded=%v", checkout, patterns, uploaded)
	}
	if script == "" {
		t.Fatal("the sums job has no sha256sum step")
	}
	if copyStep == "" || !scriptsUploaded {
		t.Errorf("the sums job must copy the two scripts/ files into dist (%q) and upload them as release-scripts (%v)", copyStep, scriptsUploaded)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	bins := []string{"mash-darwin-arm64", "mash-linux-amd64", "mash-linux-arm64",
		"mashctl-darwin-arm64", "mashctl-linux-amd64", "mashctl-linux-arm64",
		"mash-mail-darwin-arm64", "mash-mail-linux-amd64", "mash-mail-linux-arm64"}
	for _, n := range append(append(append([]string{}, bins...), releaseScripts...), releaseCIAssets...) {
		if err := os.WriteFile(filepath.Join(dir, "dist", n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "sha256sum"), []byte("#!/bin/sh\nexec shasum -a 256 \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	if _, err := exec.LookPath("sha256sum"); err != nil {
		path = shim + ":" + path
	}
	run := func() ([]byte, error) {
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+path, "RELEASE_REF=v0.4.0")
		return cmd.CombinedOutput()
	}
	if out, err := run(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	sums, _ := os.ReadFile(filepath.Join(dir, "dist", "SHA256SUMS"))
	sl := strings.Split(strings.TrimSpace(string(sums)), "\n")
	// The binaries, then the two scripts, then the SBOMs: the order release.ExpectedSums gives.
	want := append(append(append([]string{}, bins...), releaseScripts...), releaseCIAssets[:9]...)
	if len(sl) != len(want) {
		t.Fatalf("SHA256SUMS:\n%s", sums)
	}
	for i, n := range want {
		if !strings.HasSuffix(sl[i], "  "+n) {
			t.Fatalf("SHA256SUMS line %d is not %s:\n%s", i+1, n, sums)
		}
	}
	if strings.Contains(string(sums), "mash.intoto.jsonl") {
		t.Errorf("SHA256SUMS lists the provenance bundle:\n%s", sums)
	}
	// Whatever is missing, the sums are not made.
	for _, missing := range []string{"mash-linux-arm64.cdx.json", "mashctl-linux-arm64.cdx.json", "mash-mail-linux-arm64.cdx.json", "install.sh", "mash-local-nats-setup.sh"} {
		if err := os.Remove(filepath.Join(dir, "dist", missing)); err != nil {
			t.Fatal(err)
		}
		if out, err := run(); err == nil {
			t.Errorf("the sums were made without %s:\n%s", missing, out)
		}
	}
}

// The dry run: a workflow_dispatch on main runs build to the attestations and dry-run-verify, and never the guard, the draft or
// anything that publishes. A tag push never runs dry-run-verify.
func TestRelease_dryRunVerifiesAndNeverReleases(t *testing.T) {
	w := load(t, "release.yml")
	push := "${{ github.event_name == 'push' }}"
	if w.Jobs["guard"].If != push {
		t.Errorf("guard if %q, want %q: it must never run on a dispatch", w.Jobs["guard"].If, push)
	}
	if d := w.Jobs["draft"].If; !strings.Contains(d, "github.event_name == 'push'") || strings.Contains(d, "workflow_dispatch") || strings.Contains(d, "||") {
		t.Errorf("draft if %q: it must require a push and never run on a dispatch", d)
	}
	// A tag push needs the guard's success; only a dispatch on main may build past a skipped guard.
	b := w.Jobs["build"].If
	for _, must := range []string{"!cancelled()", "needs.guard.result == 'success'", "github.event_name == 'workflow_dispatch'", "github.ref == 'refs/heads/main'", "needs.guard.result == 'skipped'"} {
		if !strings.Contains(b, must) {
			t.Errorf("build if %q lacks %q", b, must)
		}
	}
	if strings.Contains(b, "needs.guard.result != ") || strings.Contains(b, "always()") {
		t.Errorf("build if %q could run after a failed guard", b)
	}
	j, ok := w.Jobs["dry-run-verify"]
	if !ok {
		t.Fatal("release.yml has no dry-run-verify job")
	}
	if !strings.Contains(j.If, "github.event_name == 'workflow_dispatch'") || !strings.Contains(j.If, "github.ref == 'refs/heads/main'") || strings.Contains(j.If, "push") {
		t.Errorf("dry-run-verify if %q", j.If)
	}
	if len(j.Permissions) != 1 || j.Permissions["contents"] != "read" || j.Permissions["id-token"] != "" {
		t.Errorf("dry-run-verify permissions %v, want contents: read only", j.Permissions)
	}
	n := jobNeeds(j.Needs)
	sort.Strings(n)
	if strings.Join(n, ",") != "attest,attest-sbom,build,sbom,sums" {
		t.Errorf("dry-run-verify needs %v", n)
	}
	for id, o := range w.Jobs {
		for _, d := range jobNeeds(o.Needs) {
			if d == "dry-run-verify" {
				t.Errorf("job %s needs dry-run-verify: the dry run must not gate anything", id)
			}
		}
	}
	var run string
	for _, st := range j.Steps {
		run += st.Run + "\n"
		if strings.Contains(st.Run, "gh release") || strings.Contains(st.Run, "git tag") || strings.Contains(st.Run, "git push") {
			t.Errorf("dry-run-verify step %q releases, tags or pushes", st.Name)
		}
	}
	for _, must := range []string{
		`gh attestation verify "$n" -R "${{ github.repository }}" --bundle mash.intoto.jsonl --signer-workflow "${{ github.repository }}/.github/workflows/release.yml" --source-ref refs/heads/main --source-digest "$GITHUB_SHA"`,
		`gh attestation verify "$n" -R "${{ github.repository }}" --signer-workflow "${{ github.repository }}/.github/workflows/release.yml" --source-ref refs/heads/main --source-digest "$GITHUB_SHA"`,
		`gh attestation verify SHA256SUMS -R "${{ github.repository }}" --bundle mash.intoto.jsonl --signer-workflow "${{ github.repository }}/.github/workflows/release.yml" --source-ref refs/heads/main --source-digest "$GITHUB_SHA"`,
		`gh attestation verify SHA256SUMS -R "${{ github.repository }}" --signer-workflow "${{ github.repository }}/.github/workflows/release.yml" --source-ref refs/heads/main --source-digest "$GITHUB_SHA"`,
		"(.dsseEnvelope.payload // .payload)",
		".predicate.invocation.configSource.entryPoint",
		".predicate.buildDefinition.externalParameters.workflow.path",
		`".github/workflows/release.yml"`,
		"--predicate-type https://cyclonedx.org/bom --format json",
		"jq -S",
		"for n in install.sh mash-local-nats-setup.sh; do",
		"mash-linux-amd64 mash-linux-arm64 mash-darwin-arm64 mashctl-linux-amd64 mashctl-linux-arm64 mashctl-darwin-arm64 mash-mail-linux-amd64 mash-mail-linux-arm64 mash-mail-darwin-arm64",
	} {
		if !strings.Contains(run, must) {
			t.Errorf("dry-run-verify lacks %q:\n%s", must, run)
		}
	}
	if strings.Count(run, "--signer-workflow") != 7 || strings.Count(run, "--source-ref refs/heads/main") != 7 || strings.Count(run, `--source-digest "$GITHUB_SHA"`) != 7 {
		t.Errorf("all seven gh attestation verify calls (the bundle and the held attestation for the binaries, the scripts and SHA256SUMS, and the SBOM) need the signer, ref and commit flags:\n%s", run)
	}
	if strings.Contains(run, "--deny-self-hosted-runners") {
		t.Errorf("the dry run must not deny self-hosted runners: our releases are built on them by design (ADR 0087):\n%s", run)
	}
	if strings.Contains(run, "--source-tag") {
		t.Error("the dry run's provenance comes from a branch: --source-tag cannot apply")
	}
	// The tag is read from the ref in guard and draft only; everything else uses RELEASE_TAG / RELEASE_REF, which are the
	// tag and its ref on a push and a non-release version and HEAD on a dispatch.
	if w.Env["RELEASE_TAG"] != "${{ github.event_name == 'push' && github.ref_name || 'v0.0.0-dryrun' }}" || w.Env["RELEASE_REF"] != "${{ github.event_name == 'push' && github.ref_name || 'HEAD' }}" {
		t.Errorf("release env: %v", w.Env)
	}
	for id, o := range w.Jobs {
		if id == "guard" || id == "draft" {
			continue
		}
		for _, st := range o.Steps {
			if strings.Contains(st.Run, "GITHUB_REF_NAME") {
				t.Errorf("job %s step %q reads GITHUB_REF_NAME; a dry run has no tag", id, st.Name)
			}
		}
	}
}

// The dry run also proves the release-notes path (ADR 0105): dry-run-notes runs the draft job's notes commands on the latest
// released version (its release notes file from 0.5.7, its change log section before), on a dispatch on main only, and can neither create a release nor affect one.
func TestRelease_dryRunNotesProvesTheNotesPathAndReleasesNothing(t *testing.T) {
	w := load(t, "release.yml")
	j, ok := w.Jobs["dry-run-notes"]
	if !ok {
		t.Fatal("release.yml has no dry-run-notes job")
	}
	if j.If != dryRunNotesIf || strings.Contains(j.If, "push") {
		t.Errorf("dry-run-notes if %q, want %q: a dispatch on main only, never a push", j.If, dryRunNotesIf)
	}
	if string(j.RunsOn) != "[self-hosted, rh-linux]" {
		t.Errorf("dry-run-notes runs-on %q", j.RunsOn)
	}
	if len(j.Permissions) != 1 || j.Permissions["contents"] != "read" {
		t.Errorf("dry-run-notes permissions %v, want contents: read only", j.Permissions)
	}
	if len(jobNeeds(j.Needs)) != 0 {
		t.Errorf("dry-run-notes needs %v: it depends on no other job", j.Needs)
	}
	for id, o := range w.Jobs {
		for _, d := range jobNeeds(o.Needs) {
			if d == "dry-run-notes" {
				t.Errorf("job %s needs dry-run-notes: the dry run must not gate anything", id)
			}
		}
	}
	var run, uses string
	for _, st := range j.Steps {
		run += st.Run + "\n"
		uses += st.Uses + "\n"
		if _, has := st.Env["GH_TOKEN"]; has || strings.Contains(fmt.Sprint(st.With), "token") {
			t.Errorf("dry-run-notes step %q carries a token", st.Name)
		}
	}
	for _, bad := range []string{"gh release", "gh ", "GH_TOKEN", "git push", "git tag -a", "git tag -s", "git tag v", "contents: write", "dist"} {
		if strings.Contains(run, bad) {
			t.Errorf("dry-run-notes runs %q:\n%s", bad, run)
		}
	}
	for _, must := range []string{"set -euo pipefail", "scripts/changelog release-page", "scripts/changelog check-entry", "scripts/changelog check-notes", "Full changes:", "compare/"} {
		if !strings.Contains(run, must) {
			t.Errorf("dry-run-notes lacks %q:\n%s", must, run)
		}
	}
	if !strings.Contains(uses, "actions/checkout@") || !strings.Contains(uses, "actions/setup-go@") {
		t.Errorf("dry-run-notes needs checkout and setup-go:\n%s", uses)
	}
	// The draft job and the dry run run the same two commands.
	var draft string
	for _, st := range w.Jobs["draft"].Steps {
		draft += st.Run + "\n"
	}
	for _, c := range []string{"scripts/changelog release-page", "scripts/changelog check-entry", "scripts/changelog check-notes"} {
		if !strings.Contains(draft, c) || !strings.Contains(run, c) {
			t.Errorf("draft and dry-run-notes must both run %q", c)
		}
	}

	var script string
	for _, st := range j.Steps {
		if strings.Contains(st.Run, "scripts/changelog release-page") {
			script = st.Run
		}
	}
	dir, x := guardRepo(t)
	g := func(args ...string) {
		t.Helper()
		if out, err := testenv.RunGit(append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	g("tag", "v0.1.0", x)
	g("commit", "-q", "--allow-empty", "-m", "second change")
	bin := t.TempDir()
	clBin := filepath.Join(bin, "changelog")
	if out, err := exec.Command("go", "build", "-o", clBin, filepath.Join(repoRoot(t), "scripts", "changelog")).CombinedOutput(); err != nil {
		t.Fatalf("building scripts/changelog: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\n[ \"$1 $2\" = \"run ./scripts/changelog\" ] || { echo \"unexpected go $*\" >&2; exit 1; }\nshift 2\nexec "+clBin+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runTemp := t.TempDir()
	runScript := func() ([]byte, error) {
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "RUNNER_TEMP="+runTemp, "GITHUB_REPOSITORY=bogworks/mash")
		return cmd.CombinedOutput()
	}
	words := strings.TrimSpace(strings.Repeat("word ", 45)) + "."
	setChangelog := func(cl string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "CHANGELOG.md"), []byte(cl), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := "## [0.1.0] - 2026-11-01\n\n### Added\n\n- old (a1b2c3d)\n"
	body := "### Summary\n\n" + words + "\n\n### Upgrading\n\nNothing to do.\n"
	// No released section at all fails clearly.
	setChangelog("# Changelog\n\n## [Unreleased]\n\n### Added\n\n- x\n")
	if out, err := runScript(); err == nil || !strings.Contains(string(out), "no released version section") {
		t.Fatalf("a change log with no released section passed: %v\n%s", err, out)
	}
	// The placeholder fails the same test the gate applies.
	setChangelog("# Changelog\n\n## [Unreleased]\n\n## [0.2.0] - 2026-11-12\n\n### Summary\n\nREPLACE THIS PARAGRAPH: " + words + "\n\n### Upgrading\n\nNothing to do.\n\n" + old)
	if out, err := runScript(); err == nil {
		t.Fatalf("the placeholder passed:\n%s", out)
	}
	// A good latest section passes, with the previous tag as the base.
	setChangelog("# Changelog\n\n## [Unreleased]\n\n### Added\n\n- unreleased\n\n## [0.2.0] - 2026-11-12\n\n" + body + "\n" + old)
	if out, err := runScript(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	b, _ := os.ReadFile(filepath.Join(runTemp, "notes.md"))
	if want := "Full changes: [v0.1.0...v0.2.0](https://github.com/bogworks/mash/compare/v0.1.0...v0.2.0)\n"; !strings.HasSuffix(string(b), want) || strings.Contains(string(b), "unreleased") {
		t.Fatalf("notes:\n%s", b)
	}
	// With no tag below the version there is no compare link, and the notes still pass.
	g("tag", "-d", "v0.1.0")
	setChangelog("# Changelog\n\n## [Unreleased]\n\n## [0.2.0] - 2026-11-12\n\n" + body)
	if out, err := runScript(); err != nil {
		t.Fatalf("no previous tag: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(runTemp, "notes.md")); strings.Contains(string(b), "Full changes:") {
		t.Fatalf("a compare link without a previous tag:\n%s", b)
	}
	// From 0.5.7 the dry run builds the page from the release notes file and holds the entry to the rubric.
	entry := body + "\n### Added\n\n- Two. [#2](https://github.com/bogworks/mash/pull/2)\n\n" +
		"Known issues: 1, [the list](https://github.com/bogworks/mash/issues/9)\n" +
		"Links: [notes](https://github.com/bogworks/mash/blob/v0.5.7/docs/release-notes/0.5.7.md), [compare](https://github.com/bogworks/mash/compare/v0.5.6...v0.5.7), [verify](https://github.com/bogworks/mash#verify-what-you-download)\n"
	setChangelog("# Changelog\n\n## [Unreleased]\n\n## [0.5.7] - 2026-11-22\n\n" + entry)
	if err := os.MkdirAll(filepath.Join(dir, "docs", "release-notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	page := body + "\n### Why\n\nPage only text.\n"
	if err := os.WriteFile(filepath.Join(dir, "docs", "release-notes", "0.5.7.md"), []byte(page), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runScript(); err != nil {
		t.Fatalf("0.5.7: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(runTemp, "notes.md")); !strings.HasPrefix(string(b), page) || strings.Contains(string(b), "Known issues:") {
		t.Fatalf("the dry run's page is not the notes file:\n%s", b)
	}
	setChangelog("# Changelog\n\n## [Unreleased]\n\n## [0.5.7] - 2026-11-22\n\n" + body)
	if out, err := runScript(); err == nil || !strings.Contains(string(out), "rubric") {
		t.Fatalf("0.5.7 with an entry that fails the rubric passed: %v\n%s", err, out)
	}
}

// A skipped job anywhere in a job's needs chain fails its implicit success(), so a dry run (guard skipped) silently skipped
// everything below build. Every job that needs build, directly or through any other job, must therefore carry an explicit
// status function, and must check each direct need's result.
func TestRelease_everyJobBelowBuildHasAStatusFunction(t *testing.T) {
	w := load(t, "release.yml")
	below := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for jn, j := range w.Jobs {
			if below[jn] {
				continue
			}
			for _, n := range jobNeeds(j.Needs) {
				if n == "build" || below[n] {
					below[jn], changed = true, true
				}
			}
		}
	}
	for _, jn := range []string{"attest", "sbom", "sums", "attest-sbom", "dry-run-verify", "draft"} {
		if !below[jn] {
			t.Errorf("job %s is not below build: the chain walk is broken", jn)
		}
	}
	for jn := range below {
		j := w.Jobs[jn]
		if !strings.Contains(j.If, "!cancelled()") && !strings.Contains(j.If, "always()") {
			t.Errorf("job %s needs build (directly or through a chain) but its if %q has no !cancelled()/always(): a skipped guard would skip it", jn, j.If)
		}
		for _, n := range jobNeeds(j.Needs) {
			ref := "needs." + n + ".result == 'success'"
			if strings.Contains(n, "-") {
				ref = "needs['" + n + "'].result == 'success'"
			}
			if !strings.Contains(j.If, ref) {
				t.Errorf("job %s needs %s but its if does not require %s", jn, n, ref)
			}
		}
	}
}

// git diff drops the source of a rename unless told not to: `git mv .mergify.yml elsewhere` would list only "elsewhere" and
// escape adr-lint's protected-path check (and a code file renamed into docs/ would skip CI). Every changed-path list a
// workflow computes passes --no-renames, so the old path is listed too.
func TestWorkflows_changedFileListsKeepRenameSources(t *testing.T) {
	files, _ := filepath.Glob("../../.github/workflows/*.yml")
	seen := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") || !strings.Contains(line, "git") || !strings.Contains(line, " diff ") {
				continue
			}
			if !strings.Contains(line, "--name-only") && !strings.Contains(line, "--name-status") {
				continue
			}
			seen++
			if !strings.Contains(line, "--no-renames") {
				t.Errorf("%s:%d lists changed files without --no-renames (a rename's old path would be missing): %s", filepath.Base(f), i+1, strings.TrimSpace(line))
			}
		}
	}
	if seen < 2 {
		t.Errorf("found %d changed-file lists in the workflows, want adr-lint.yml's and ci.yml's", seen)
	}
}

// skipExpected is the intended semantic: only a Mergify merge-queue draft is skipped. All three must hold, because a pull
// request author controls the branch name.
func skipExpected(ref, headRepo, author, repo string) bool {
	return strings.HasPrefix(ref, "mergify/merge-queue/") && headRepo == repo && author == "mergify[bot]"
}

// The adr-lint job is skipped (reported SKIPPED, which Mergify and the ruleset accept) on a Mergify queue draft and on
// nothing else. The condition is pinned to one exact string; the table checks the intended semantic on that shape.
func TestADRLint_skipsOnlyMergifyQueueDrafts(t *testing.T) {
	j := load(t, "adr-lint.yml").Jobs["adr-lint"]
	if j.If == "" {
		t.Fatal("adr-lint job has no if: a queue draft would fail it")
	}
	const want = "${{ !(startsWith(github.event.pull_request.head.ref, 'mergify/merge-queue/') && " +
		"github.event.pull_request.head.repo.full_name == github.repository && " +
		"github.event.pull_request.user.login == 'mergify[bot]') }}"
	if strings.TrimSpace(j.If) != want {
		t.Fatalf("adr-lint job if = %q, want %q", j.If, want)
	}
	for _, clause := range []string{
		"startsWith(github.event.pull_request.head.ref, 'mergify/merge-queue/')",
		"github.event.pull_request.head.repo.full_name == github.repository",
		"github.event.pull_request.user.login == 'mergify[bot]'",
	} {
		if !strings.Contains(j.If, clause) {
			t.Errorf("adr-lint if lacks clause %q", clause)
		}
	}
	if r := string(j.RunsOn); r != "[self-hosted, rh-gate]" {
		t.Errorf("adr-lint runs-on = %q, want [self-hosted, rh-gate]", r)
	}
	// The job runs unless the exact expression shape (!(A && B && C)) is true of the event.
	runs := func(ref, headRepo, author, repo string) bool {
		a := strings.HasPrefix(ref, "mergify/merge-queue/")
		b := headRepo == repo
		c := author == "mergify[bot]"
		return !(a && b && c)
	}
	const repo = "bogworks/mash"
	for _, c := range []struct {
		name                  string
		ref, headRepo, author string
		skip                  bool
	}{
		{"queue draft", "mergify/merge-queue/abc", repo, "mergify[bot]", true},
		{"ordinary branch, human", "feature/x", repo, "randyb", false},
		{"fork on a queue ref", "mergify/merge-queue/abc", "evil/mash", "mergify[bot]", false},
		{"human on a queue ref", "mergify/merge-queue/abc", repo, "randyb", false},
		{"no trailing slash", "mergify/merge-queue", repo, "mergify[bot]", false},
		{"bot on an ordinary ref", "feature/x", repo, "mergify[bot]", false},
	} {
		if got := skipExpected(c.ref, c.headRepo, c.author, repo); got != c.skip {
			t.Errorf("%s: skipExpected = %v, want %v", c.name, got, c.skip)
		}
		if got := !runs(c.ref, c.headRepo, c.author, repo); got != c.skip {
			t.Errorf("%s: expression skips = %v, want %v", c.name, got, c.skip)
		}
	}
}

// test (macos) uses the host's shared module cache: it exports neither GOPATH nor GOMODCACHE, verifies the cache with
// `go mod verify` after setup-go and before go vet, and never removes the toolchain cache under RUNNER_TOOL_CACHE.
func TestCI_macosUsesTheSharedModuleCacheAndVerifiesIt(t *testing.T) {
	j := load(t, "release.yml").Jobs["test-macos"]
	setup, verify, vet := -1, -1, -1
	for i, st := range j.Steps {
		if strings.Contains(st.Run, "GOMODCACHE") || strings.Contains(st.Run, "GOPATH") || strings.Contains(st.Run, "gomod") {
			t.Errorf("step %d (%q) touches GOPATH or GOMODCACHE; the job must use the host's shared module cache", i+1, st.Name)
		}
		if _, ok := st.Env["GOMODCACHE"]; ok {
			t.Errorf("step %d sets GOMODCACHE", i+1)
		}
		if _, ok := st.Env["GOPATH"]; ok {
			t.Errorf("step %d sets GOPATH", i+1)
		}
		if strings.Contains(st.Run, "RUNNER_TOOL_CACHE") {
			t.Errorf("step %d (%q) touches RUNNER_TOOL_CACHE; the job must not remove Go from the tool cache", i+1, st.Name)
		}
		switch {
		case strings.HasPrefix(st.Uses, "actions/setup-go@"):
			setup = i
		case strings.Contains(st.Run, "go mod verify"):
			verify = i
			if !strings.Contains(st.Run, "set -euo pipefail") {
				t.Errorf("the go mod verify step must set -euo pipefail: %q", st.Run)
			}
		case strings.Contains(st.Run, "go vet"):
			vet = i
		}
	}
	for _, e := range []string{"GOPATH", "GOMODCACHE"} {
		if _, ok := j.Env[e]; ok {
			t.Errorf("job env sets %s", e)
		}
	}
	if setup < 0 || verify < 0 || vet < 0 || !(setup < verify && verify < vet) {
		t.Errorf("want setup-go < go mod verify < go vet, got steps %d, %d, %d (0 is missing)", setup+1, verify+1, vet+1)
	}
}

// Every artifact the release workflow hands between jobs expires after one day.
func TestRelease_everyUploadArtifactKeepsOneDay(t *testing.T) {
	n := 0
	for id, j := range load(t, "release.yml").Jobs {
		for i, st := range j.Steps {
			if !strings.HasPrefix(st.Uses, "actions/upload-artifact@") {
				continue
			}
			n++
			if got := fmt.Sprint(st.With["retention-days"]); got != "1" {
				t.Errorf("release.yml job %s step %d: upload-artifact retention-days is %q, want 1", id, i+1, got)
			}
		}
	}
	if n == 0 {
		t.Error("release.yml has no upload-artifact step")
	}
}

// test (linux, eph) is advisory (ADR 0123): it is not in pr-check's needs or its verdict, not in RequiredChecks, and
// .mergify.yml never names it, so it gates no merge and no release.
func TestCI_ephShadowJobGatesNothing(t *testing.T) {
	w := load(t, "ci.yml")
	if _, ok := w.Jobs["test-eph"]; ok {
		t.Fatal("ci.yml has test-eph: the eph pilot runs nightly (nightly.yml), never per change")
	}
	n := load(t, "nightly.yml")
	ej, ok := n.Jobs["test-eph"]
	if !ok {
		t.Fatal("nightly.yml has no test-eph job")
	}
	if strings.Contains(fmt.Sprint(w.Jobs["pr-check"].Needs), "test-eph") {
		t.Errorf("pr-check needs test-eph, which is advisory (ADR 0123): %v", w.Jobs["pr-check"].Needs)
	}
	for _, st := range w.Jobs["pr-check"].Steps {
		if strings.Contains(st.Run, "eph") || strings.Contains(fmt.Sprint(st.Env), "test-eph") {
			t.Errorf("pr-check reads test-eph: %+v", st)
		}
	}
	for _, c := range RequiredChecks {
		if strings.Contains(c, "eph") {
			t.Errorf("RequiredChecks names %q: test (linux, eph) is advisory", c)
		}
	}
	b, err := os.ReadFile("../../.mergify.yml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "eph") {
		t.Error(".mergify.yml mentions the eph job: it must not be a queue condition")
	}
	on, _ := n.On.(map[string]any)
	if _, ok := on["schedule"]; !ok || on["pull_request"] != nil || on["push"] != nil {
		t.Errorf("nightly.yml must trigger on schedule (and workflow_dispatch) only: %v", on)
	}
	if ej.ContinueOnError != nil || ej.TimeoutMinutes != 75 {
		t.Errorf("test-eph runs the whole suite on one runner, with 75 minutes, and never uses continue-on-error: %+v", ej)
	}
}

// ADR 0148: a release builds mashctl beside mash. Every job that handles the binaries names mashctl: the build builds it
// twice and uploads it, the sbom job makes its SBOM, the attest jobs attest the binary and its SBOM, the sums job lists
// both, and the verify job loops over all eight names.
func TestRelease_mashctlIsBuiltAndCarriedThroughEveryJob(t *testing.T) {
	w := load(t, "release.yml")
	text := func(jn string) string {
		var b strings.Builder
		for _, st := range w.Jobs[jn].Steps {
			b.WriteString(st.Run + "\n")
			for k, v := range st.With {
				b.WriteString(fmt.Sprintf("%s=%v\n", k, v))
			}
		}
		return b.String()
	}
	for jn, wants := range map[string][]string{
		"build":          {"build-twice", "mashctl-${GOOS_T}-${GOARCH_T}", "name=mashctl-${{ matrix.goos }}-${{ matrix.goarch }}"},
		"sbom":           {"mashctl", "name=sbom-mashctl-${{ matrix.goos }}-${{ matrix.goarch }}"},
		"attest":         {"pattern=mashctl-*", "dist/mashctl-linux-amd64", "dist/mashctl-darwin-arm64"},
		"attest-sbom":    {"subject-path=dist/mashctl-${{ matrix.goos }}-${{ matrix.goarch }}", "sbom-path=dist/mashctl-${{ matrix.goos }}-${{ matrix.goarch }}.cdx.json"},
		"sums":           {"mashctl-linux-amd64", "mashctl-darwin-arm64.cdx.json"},
		"draft":          {"dist/mashctl-linux-arm64", "dist/mashctl-linux-arm64.cdx.json"},
		"dry-run-verify": {"mashctl-linux-amd64", "mashctl-darwin-arm64"},
	} {
		got := text(jn)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("job %s does not mention %q:\n%s", jn, want, got)
			}
		}
	}
	// scripts/build-twice names the program it builds, and the workflow asks for mashctl by name.
	if !strings.Contains(text("build"), `"dist/$name" mashctl`) {
		t.Error("the build job does not pass mashctl to scripts/build-twice")
	}
}

// binaryPatterns are the download-artifact patterns that select binary artifacts. mash-<os>-<arch> is selected by
// mash-[dl]* (mash-darwin-* and mash-linux-*), so that neither it nor mashctl-* can catch mash-mail-<os>-<arch>.
var binaryPatterns = []string{"mash-[dl]*", "mashctl-*", "mash-mail-*"}

// mash-mail is built and carried through every job like mashctl, and no artifact pattern selects another program's
// binaries: mash-* would also match mash-mail-*, so the mash pattern is mash-[dl]*.
func TestRelease_mashMailIsBuiltAndCarriedThroughEveryJob(t *testing.T) {
	w := load(t, "release.yml")
	text := func(jn string) string {
		var b strings.Builder
		for _, st := range w.Jobs[jn].Steps {
			b.WriteString(st.Run + "\n")
			for k, v := range st.With {
				b.WriteString(fmt.Sprintf("%s=%v\n", k, v))
			}
		}
		return b.String()
	}
	for jn, wants := range map[string][]string{
		"build":          {"build-twice", "mash-mail-${GOOS_T}-${GOARCH_T}", "name=mash-mail-${{ matrix.goos }}-${{ matrix.goarch }}"},
		"sbom":           {"for program in mash mashctl mash-mail; do", "name=sbom-mash-mail-${{ matrix.goos }}-${{ matrix.goarch }}"},
		"attest":         {"pattern=mash-mail-*", "dist/mash-mail-linux-amd64", "dist/mash-mail-darwin-arm64"},
		"attest-sbom":    {"subject-path=dist/mash-mail-${{ matrix.goos }}-${{ matrix.goarch }}", "sbom-path=dist/mash-mail-${{ matrix.goos }}-${{ matrix.goarch }}.cdx.json"},
		"sums":           {"mash-mail-linux-amd64", "mash-mail-darwin-arm64.cdx.json"},
		"draft":          {"dist/mash-mail-linux-arm64", "dist/mash-mail-linux-arm64.cdx.json"},
		"dry-run-verify": {"mash-mail-linux-amd64", "mash-mail-darwin-arm64"},
	} {
		got := text(jn)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("job %s does not mention %q:\n%s", jn, want, got)
			}
		}
	}
	if !strings.Contains(text("build"), `"dist/$name" mash-mail`) {
		t.Error("the build job does not pass mash-mail to scripts/build-twice")
	}
	// Each binary artifact is selected by exactly one of the patterns: none catches another program's name.
	for _, prog := range Programs {
		for _, tg := range Targets {
			name := prog + "-" + tg.GOOS + "-" + tg.GOARCH
			n := 0
			for _, bp := range binaryPatterns {
				if m, _ := path.Match(bp, name); m {
					n++
				}
			}
			if n != 1 {
				t.Errorf("artifact %s is selected by %d of the binary patterns %v", name, n, binaryPatterns)
			}
		}
	}
	// The jobs that download by pattern use only these patterns and the SBOM pattern, never a bare mash-*.
	for _, jn := range []string{"sums", "attest"} {
		for _, st := range w.Jobs[jn].Steps {
			if pat, _ := st.With["pattern"].(string); pat != "" && pat != "sbom-*" && !slices.Contains(binaryPatterns, pat) {
				t.Errorf("job %s downloads by pattern %q, which is not one of %v", jn, pat, binaryPatterns)
			}
		}
	}
}

// ADR 0150: the two scripts travel with the binaries. The sums job copies them from the checkout and lists them between the
// binaries and the SBOMs, hands them on as one artifact, the attest job makes them subjects of the provenance, the draft job
// attaches them (after comparing them with the repository's own files at the tagged commit) and the dry run verifies them.
func TestRelease_scriptsAreCarriedThroughEveryJob(t *testing.T) {
	w := load(t, "release.yml")
	text := func(jn string) string {
		var b strings.Builder
		for _, st := range w.Jobs[jn].Steps {
			b.WriteString(st.Run + "\n")
			for k, v := range st.With {
				b.WriteString(fmt.Sprintf("%s=%v\n", k, v))
			}
		}
		return b.String()
	}
	for jn, wants := range map[string][]string{
		"sums":           {"cp scripts/install.sh scripts/mash-local-nats-setup.sh dist/", "install.sh mash-local-nats-setup.sh \\", "name=release-scripts"},
		"attest":         {"name=release-scripts", "dist/install.sh", "dist/mash-local-nats-setup.sh"},
		"draft":          {"dist/install.sh dist/mash-local-nats-setup.sh", `git show "$commit:scripts/$n" | cmp -s - "dist/$n"`},
		"dry-run-verify": {"for n in install.sh mash-local-nats-setup.sh; do"},
	} {
		got := text(jn)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("job %s does not mention %q:\n%s", jn, want, got)
			}
		}
	}
	// The order in sums' sha256sum line is release.ExpectedSums's: binaries, scripts, SBOMs.
	sums := text("sums")
	i, j, k := strings.Index(sums, "mash-mail-linux-arm64 \\"), strings.Index(sums, "install.sh mash-local-nats-setup.sh \\"), strings.Index(sums, "mash-darwin-arm64.cdx.json")
	if !(i >= 0 && i < j && j < k) {
		t.Errorf("sha256sum line is not binaries, scripts, SBOMs:\n%s", sums)
	}
	// No SBOM job or artifact handles the scripts: they have none.
	if strings.Contains(text("sbom"), "install.sh") || strings.Contains(text("attest-sbom"), "install.sh") {
		t.Error("the scripts have no SBOM")
	}
}

// TestMacosStrayProcessCheck: the test-macos job ends with a check that a test left no process running from the job's
// temporary folder (#2163). It only detects, and runs even when go test failed.
func TestMacosStrayProcessCheck(t *testing.T) {
	if os.Getenv("MASH_STRAY_CHILD") != "" {
		// This is the stray: a copy of the test binary, started below from RUNNER_TEMP. It only has to stay alive.
		time.Sleep(30 * time.Second)
		return
	}
	steps := load(t, "release.yml").Jobs["test-macos"].Steps
	idx := func(name string) int {
		for i, st := range steps {
			if st.Name == name {
				return i
			}
		}
		t.Fatalf("test-macos has no step %q", name)
		return -1
	}
	gt, chk, leave := idx("go test"), idx("No test process left running"), idx("Leave nothing behind")
	if !(gt < chk && chk < leave) {
		t.Fatalf("step order go test=%d, check=%d, Leave nothing behind=%d: want the check between them", gt, chk, leave)
	}
	if steps[chk].If != "always()" {
		t.Errorf("check if = %q, want always()", steps[chk].If)
	}
	script := steps[chk].Run
	if strings.Contains(script, "kill") {
		t.Error("the check must only detect, never signal a process")
	}
	rt := filepath.Join(t.TempDir(), "run ner") // a space in RUNNER_TEMP must still match
	if err := os.MkdirAll(rt, 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	run := func() (string, error) {
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "RUNNER_TEMP="+rt, "PATH="+path)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run(); err != nil || out != "" {
		t.Fatalf("nothing running from RUNNER_TEMP: err=%v output=%q, want exit 0 and no output", err, out)
	}
	badBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(badBin, "ps"), []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	good := path
	path = badBin + string(os.PathListSeparator) + good
	if out, err := run(); err == nil {
		t.Fatalf("ps failed but the check exited 0: %s", out)
	}
	path = good
	// The stray is a copy of this test binary, not of /bin/sleep: on macOS a copied Apple system binary can be killed
	// at exec (platform binary and arm64e rules), so it was gone before the check ran. A Go binary copies cleanly.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(rt, "x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(dir, "stray")
	if err := os.WriteFile(stray, data, 0o755); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(stray, "-test.run=^TestMacosStrayProcessCheck$")
	child.Env = append(os.Environ(), "MASH_STRAY_CHILD=1")
	// A new session has no controlling terminal, as a leftover mash serve does (H1).
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait is called once, here; the cleanup kills the process and waits on the channel. The test must prove the stray
	// is alive: on macOS 15.8 (CI host) a copied /bin/sleep is killed at exec (SIGKILL, code signature), so there was
	// no stray and the test passed vacuously.
	exited := make(chan struct{})
	go func() { _ = child.Wait(); close(exited) }()
	t.Cleanup(func() { _ = child.Process.Kill(); <-exited })
	notAlive := func() {
		t.Helper()
		t.Fatalf("the stray child exited before the check ran: %v; the test would pass silently", child.ProcessState)
	}
	select {
	case <-exited:
		notAlive()
	case <-time.After(200 * time.Millisecond):
	}
	out, err := run()
	select {
	case <-exited:
		notAlive()
	default:
	}
	if err == nil {
		t.Fatalf("a process runs from RUNNER_TEMP but the check exited 0: %s", out)
	}
	if pid := fmt.Sprint(child.Process.Pid); !strings.Contains(out, pid) || !strings.Contains(out, "#2163") {
		t.Errorf("output lacks pid %s or #2163: %s", pid, out)
	}
}

// full-tier is what keeps the checks of a pull request push from merging it (ADR 0273): run as written in ci.yml, it passes only
// when the three heavy jobs succeeded, or the change is docs-only, or test-policy was skipped on policy=false.
func TestCI_fullTierVerdict(t *testing.T) {
	j := load(t, "ci.yml").Jobs["full-tier"]
	if want := "${{ always() && github.event_name == 'pull_request' && startsWith(github.head_ref, 'mergify/merge-queue/') && github.event.pull_request.head.repo.full_name == github.repository && github.event.pull_request.user.login == 'mergify[bot]' }}"; j.If != want || j.Name != "" || j.ContinueOnError != nil {
		t.Fatalf("full-tier must run on a queue draft only, strictly and under its own id: %+v", j)
	}
	for _, n := range []string{"changes", "test", "test-policy", "reproducible"} {
		if !slices.Contains(jobNeeds(j.Needs), n) {
			t.Errorf("full-tier does not need %s: %v", n, j.Needs)
		}
	}
	var verdict step
	for _, st := range j.Steps {
		if st.Run != "" {
			verdict = st
		}
	}
	for k, want := range map[string]string{
		"CHANGES": "${{ needs.changes.result }}",
		"CODE":    "${{ needs.changes.outputs.code }}",
		"TEST":    "${{ needs.test.result }}",
		"POLICY":  "${{ needs.test-policy.result }}",
		"REPRO":   "${{ needs.reproducible.result }}",

		"POLICY_CODE": "${{ needs.changes.outputs.policy }}",
	} {
		if verdict.Env[k] != want {
			t.Errorf("full-tier env %s = %q, want %q", k, verdict.Env[k], want)
		}
	}
	for _, c := range []struct {
		changes, code, test, policy, repro string
		ok                                 bool
		policyCode                         string
	}{
		{"success", "true", "success", "success", "success", true, ""},
		{"success", "false", "skipped", "skipped", "skipped", true, ""},
		{"success", "true", "skipped", "success", "success", false, ""},
		{"success", "true", "success", "skipped", "success", false, ""},
		{"success", "true", "success", "success", "skipped", false, ""},
		{"success", "true", "failure", "success", "success", false, ""},
		{"success", "", "skipped", "skipped", "skipped", false, ""},
		{"success", "false", "failure", "skipped", "skipped", false, ""},
		{"success", "false", "skipped", "cancelled", "skipped", false, ""},
		{"failure", "", "success", "success", "success", false, ""},
		{"success", "true", "success", "skipped", "success", true, "false"},
		{"success", "true", "success", "skipped", "success", false, "true"},
		{"success", "", "success", "skipped", "success", false, "false"},
		{"failure", "true", "success", "skipped", "success", false, "false"},
		{"success", "true", "success", "failure", "success", false, "false"},
		{"success", "true", "success", "cancelled", "success", false, "false"},
		{"success", "true", "skipped", "skipped", "success", false, "false"},
	} {
		cmd := exec.Command("bash", "-c", verdict.Run)
		cmd.Env = append(os.Environ(), "CHANGES="+c.changes, "CODE="+c.code, "TEST="+c.test, "POLICY="+c.policy, "REPRO="+c.repro, "POLICY_CODE="+c.policyCode)
		if out, err := cmd.CombinedOutput(); (err == nil) != c.ok {
			t.Errorf("%+v: ok=%v (%s)", c, err == nil, out)
		}
	}
}
