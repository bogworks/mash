package release

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// queueTestLabel is the label of the runners that take the queue's two Linux test jobs, and nothing else (ADR 0278).
const queueTestLabel = "mash-queue-test"

// labelUses adds to out the path of every key and value under v that contains label, with the value.
func labelUses(v any, path, label string, out map[string]string) {
	switch n := v.(type) {
	case map[string]any:
		for k, e := range n {
			if strings.Contains(k, label) {
				out[path+"/"+k] = k
			}
			labelUses(e, path+"/"+k, label, out)
		}
	case []any:
		for i, e := range n {
			labelUses(e, fmt.Sprintf("%s/%d", path, i), label, out)
		}
	case string:
		if strings.Contains(n, label) {
			out[path] = n
		}
	}
}

// On a queue draft the halves of test (linux) and test (linux, policy) run on [self-hosted, mash-queue-test], and off it on rh-linux as before. No
// other place in any workflow names the label, whatever form it takes: not another job, a matrix, a step or an env value.
func TestQueueTestRunners_onlyTheTwoLinuxTestJobs(t *testing.T) {
	const form = `${{ startsWith(github.head_ref, 'mergify/merge-queue/') && github.event.pull_request.head.repo.full_name == github.repository && github.event.pull_request.user.login == 'mergify[bot]' && fromJSON('["self-hosted","mash-queue-test"]') || fromJSON('["self-hosted","rh-linux"]') }}`
	want := map[string]string{
		"ci.yml/jobs/test-part/runs-on":   form,
		"ci.yml/jobs/test-policy/runs-on": form,
	}
	files, err := filepath.Glob("../../.github/workflows/*.y*ml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows: %v", err)
	}
	got := map[string]string{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: not valid YAML: %v", f, err)
		}
		labelUses(doc, filepath.Base(f), queueTestLabel, got)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("places that name %s:\n got %q\nwant %q", queueTestLabel, got, want)
	}
	jobs := load(t, "ci.yml").Jobs
	for id, name := range map[string]string{"test-part": "test (linux, part ${{ matrix.shard }} of 2)", "test-policy": "test (linux, policy)"} {
		if jobs[id].Name != name {
			t.Errorf("ci.yml job %s is named %q, want %q", id, jobs[id].Name, name)
		}
	}
}

// docs/ci-table.md names the label and says what a queue draft does when no runner carries it.
func TestCITable_namesTheQueueTestRunners(t *testing.T) {
	b, err := os.ReadFile("../../docs/ci-table.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"On a queue draft the two halves of `test (linux)` and `test (linux, policy)` run on the runners labelled `" + queueTestLabel + "`, and no other job does",
		"When no runner carries `" + queueTestLabel + "`, these jobs wait until one gets the label.",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("docs/ci-table.md does not say %q", want)
		}
	}
}
