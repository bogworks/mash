package release

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// queue-draft-runs.yml cancels the unfinished runs of a closed merge-queue draft (ADR 0277). It runs only when a pull request
// closes, holds actions: write and nothing else, checks nothing out, and acts on Mergify's own draft only, by the guard of ADR 0222.
func TestQueueDraftRuns_workflow(t *testing.T) {
	w := load(t, "queue-draft-runs.yml")
	if want := (map[string]any{"pull_request": map[string]any{"types": []any{"closed"}}}); !reflect.DeepEqual(w.On, want) {
		t.Errorf("on = %v, want exactly %v", w.On, want)
	}
	if want := (permissions{"actions": "write"}); !reflect.DeepEqual(w.Permissions, want) {
		t.Errorf("permissions = %v, want exactly %v", w.Permissions, want)
	}
	j, ok := w.Jobs["queue-draft-runs"]
	if !ok || len(w.Jobs) != 1 || len(j.Steps) != 1 {
		t.Fatalf("jobs = %v, want the one job queue-draft-runs with one step", w.Jobs)
	}
	const guard = "${{ startsWith(github.head_ref, 'mergify/merge-queue/') && github.event.pull_request.head.repo.full_name == github.repository && github.event.pull_request.user.login == 'mergify[bot]' }}"
	if j.If != guard {
		t.Errorf("if = %q, want %q", j.If, guard)
	}
	if j.Permissions != nil {
		t.Errorf("the job sets its own permissions %v", j.Permissions)
	}
	if got := runsOnKey(j.RunsOn); got != gateLabels {
		t.Errorf("runs-on = %q, want %s", got, gateLabels)
	}
	st := j.Steps[0]
	if st.Uses != "" || strings.Contains(st.Run, "${{") {
		t.Errorf("the step must use no action and take every value through env: uses %q, run:\n%s", st.Uses, st.Run)
	}
	if want := (map[string]string{"GH_TOKEN": "${{ github.token }}", "REPO": "${{ github.repository }}", "BRANCH": "${{ github.head_ref }}", "SELF": "${{ github.run_id }}"}); !reflect.DeepEqual(st.Env, want) {
		t.Errorf("env = %v, want exactly %v", st.Env, want)
	}
	if j.ContinueOnError != nil || st.ContinueOnError != nil {
		t.Error("continue-on-error would hide a failed call")
	}
}

// ghRuns is a stand-in gh for the step: the listing answers two pages of runs (the second only with --paginate) through the step's
// own --jq filter, a cancel is logged and fails for the ids in $CANCEL_FAILS, and a run's status is $STATUS_AFTER.
const ghRuns = `#!/bin/bash
set -eu
[ "$1" = api ] || exit 9
expr= pages=1 path= method=GET branch=
shift
while [ $# -gt 0 ]; do
  case "$1" in
    --jq) expr=$2; shift ;;
    --paginate) pages="1 2" ;;
    -X) method=$2; shift ;;
    -f) case "$2" in branch=*) branch=${2#branch=} ;; esac; shift ;;
    *) path=$1 ;;
  esac
  shift
done
case "$method $path" in
  "GET repos/o/r/actions/runs")
    [ -z "${LIST_FAILS:-}" ] || { echo "HTTP 502" >&2; exit 1; }
    [ "$branch" = "$BRANCH" ] || { echo "listed branch '$branch'" >&2; exit 1; }
    for p in $pages; do jq -r "$expr" "$DIR/page$p.json"; done ;;
  "POST repos/o/r/actions/runs/"*/cancel)
    id=${path#repos/o/r/actions/runs/}; id=${id%/cancel}
    echo "$id" >> "$DIR/cancels"
    case " ${CANCEL_FAILS:-} " in *" $id "*) echo "HTTP 409 for $id" >&2; exit 1 ;; esac ;;
  "GET repos/o/r/actions/runs/"*)
    [ -n "${STATUS_AFTER:-}" ] || { echo "HTTP 500" >&2; exit 1; }
    echo "{\"status\":\"$STATUS_AFTER\"}" | jq -r "$expr" ;;
  *) echo "unexpected call: $method $path" >&2; exit 1 ;;
esac
`

func TestQueueDraftRuns_script(t *testing.T) {
	needJQ(t)
	const branch = "mergify/merge-queue/abc"
	run := func(id int, status, branch, repo string) string {
		return fmt.Sprintf(`{"id":%d,"status":%q,"head_branch":%q,"head_repository":{"full_name":%q}}`, id, status, branch, repo)
	}
	page1 := []string{
		run(1, "queued", branch, "o/r"),
		run(2, "in_progress", branch, "o/r"),
		run(3, "waiting", branch, "o/r"),
		run(4, "pending", branch, "o/r"),
		run(5, "completed", branch, "o/r"),
		run(6, "in_progress", branch, "o/r"), // the run of this workflow itself
		run(7, "in_progress", branch+"d", "o/r"),
		run(8, "in_progress", branch, "fork/r"),
		run(9, "in_progress", "main", "o/r"),
	}
	page2 := []string{run(10, "in_progress", branch, "o/r")}
	script := load(t, "queue-draft-runs.yml").Jobs["queue-draft-runs"].Steps[0].Run
	for _, c := range []struct {
		name    string
		env     []string
		cancels string
		ok      bool
		out     string
	}{
		{"every unfinished run of the draft, and no other", nil, "1 2 3 4 10", true, "run 10: cancelled"},
		{"a run that ended meanwhile is no error", []string{"CANCEL_FAILS=2", "STATUS_AFTER=completed"}, "1 2 3 4 10", true, "run 2: ended by itself"},
		{"a refused cancel fails, after the others were tried", []string{"CANCEL_FAILS=2", "STATUS_AFTER=in_progress"}, "1 2 3 4 10", false, "run 2: not cancelled: HTTP 409 for 2"},
		{"a refused cancel and an unreadable status fail", []string{"CANCEL_FAILS=10"}, "1 2 3 4 10", false, "run 10: not cancelled: HTTP 409 for 10"},
		{"a failed listing fails", []string{"LIST_FAILS=1"}, "", false, "HTTP 502"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{
				"gh":         ghRuns,
				"page1.json": `{"workflow_runs":[` + strings.Join(page1, ",") + `]}`,
				"page2.json": `{"workflow_runs":[` + strings.Join(page2, ",") + `]}`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-e", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "DIR="+dir, "REPO=o/r", "BRANCH="+branch, "SELF=6")
			cmd.Env = append(cmd.Env, c.env...)
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.ok || !strings.Contains(string(out), c.out) {
				t.Errorf("err %v (want ok=%v), output lacks %q:\n%s", err, c.ok, c.out, out)
			}
			got, _ := os.ReadFile(filepath.Join(dir, "cancels"))
			if s := strings.Join(strings.Fields(string(got)), " "); s != c.cancels {
				t.Errorf("cancelled %q, want %q", s, c.cancels)
			}
		})
	}
}

// TestQueueJobsUseQueueRunners pins which jobs move to the mash-queue runners on a queue draft, and the list each keeps everywhere
// else (ADR 0222, ADR 0277): every job a draft runs but label-reset and
// security.yml's changes, gate jobs of seconds.
func TestQueueJobsUseQueueRunners(t *testing.T) {
	want := map[string]string{
		"ci.yml/changes":                gateLabels,
		"ci.yml/test":                   linuxLabels,
		"ci.yml/test-policy":            linuxLabels,
		"ci.yml/reproducible":           linuxLabels,
		"ci.yml/adr-numbers":            linuxLabels,
		"ci.yml/docs-lint":              gateLabels,
		"ci.yml/full-tier":              gateLabels,
		"ci.yml/pr-check":               gateLabels,
		"lint.yml/changes":              gateLabels,
		"lint.yml/lint":                 linuxLabels,
		"lint.yml/changelog-notes":      linuxLabels,
		"security.yml/govulncheck":      linuxLabels,
		"security.yml/codeql":           linuxLabels,
		"policy-tests.yml/policy-tests": linuxLabels,
	}
	got := map[string]string{}
	for f, w := range all(t) {
		for id, j := range w.Jobs {
			if normal, ok := queueLabels(string(j.RunsOn)); ok {
				got[f+"/"+id] = normal
			}
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("jobs with the queue form of runs-on:\n got %v\nwant %v", got, want)
	}
}
