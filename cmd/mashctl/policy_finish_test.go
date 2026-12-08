//go:build policy

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
)

func TestFinishOutcomes(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		st      policyapply.Status
		err     error
		code    int
		outcome string
		stdout  []string
		stderr  []string
	}{
		{name: "applied", st: appliedStatus(), code: 0, outcome: "applied",
			stdout: []string{"  tls://nats1:4222  generation 2", "applied: generation 2 is in force on 2 of 2 servers\n"}},
		{name: "dry run", args: []string{"--dry-run"}, st: policyapply.Status{State: policyapply.StateDryRun}, code: 0,
			outcome: "dry-run", stdout: []string{"nothing was changed\n"}},
		{name: "nothing pending", err: fmt.Errorf("%w", policyapply.ErrNothingPending), code: 1, outcome: "refused",
			stderr: []string{"not applied: no generation is pending; nothing to finish\n"}},
		{name: "not stored", err: policyapply.ErrPendingNotStored, code: 1, outcome: "refused",
			stderr: []string{"not applied: a generation is pending but the file that made it is not stored; nothing was changed\n",
				"hint: apply the file that made it: mashctl policy apply FILE\n"}},
		{name: "partial", st: partialStatus(), err: fmt.Errorf("%w: x", engine.ErrPending), code: 1, outcome: "partial",
			stderr: []string{"error: generation 2 reached 1 of 2 servers; it is pending\n",
				"  tls://nats1:4222  generation 2  enforces the new rules\n",
				"  tls://nats2:4222  generation 1  still on the old rules\n",
				"hint: when every server answers, finish it: mashctl policy apply --finish\n"}},
		{name: "generation moved", err: &policyapply.GenerationMovedError{InForce: 3}, code: 1, outcome: "conflict",
			stderr: []string{"not applied: generation 3 was applied by someone else during this run; nothing was changed\n"}},
		{name: "refusals", err: &engine.Refusals{List: []listset.Refusal{{Stage: "check", Entry: "e", Reason: "r"}}}, code: 1,
			outcome: "refused", stderr: []string{"  [check] e: r\n"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := applyFixture(t)
			f := &fakeEngine{st: c.st, err: c.err, plan: &listset.Plan{}}
			useEngine(t, f)
			args := append([]string{"policy", "apply", "--finish"}, c.args...)
			out, errb, code := p.run(args...)
			if code != c.code || f.calls != 1 || f.fin.DryRun != (len(c.args) > 0) {
				t.Fatalf("exit %d calls %d dry %v\n%s\n%s", code, f.calls, f.fin.DryRun, out, errb)
			}
			for _, w := range c.stdout {
				if !strings.Contains(out, w) {
					t.Errorf("stdout lacks %q:\n%s", w, out)
				}
			}
			for _, w := range c.stderr {
				if !strings.Contains(errb, w) {
					t.Errorf("stderr lacks %q:\n%s", w, errb)
				}
			}
			if !f.closed {
				t.Error("engine not closed")
			}
			// the same run with --json
			p2 := applyFixture(t)
			useEngine(t, &fakeEngine{st: c.st, err: c.err, plan: &listset.Plan{}})
			out, errb, code = p2.run(append([]string{"--json"}, args...)...)
			var j map[string]any
			if e := json.Unmarshal([]byte(out), &j); e != nil || code != c.code || j["outcome"] != c.outcome {
				t.Fatalf("json: exit %d %v\n%s\n%s", code, e, out, errb)
			}
		})
	}
}

func TestFinishJSONShapes(t *testing.T) {
	p := applyFixture(t)
	useEngine(t, &fakeEngine{st: partialStatus(), err: engine.ErrPending})
	out, _, code := p.run("--json", "policy", "apply", "--finish")
	var j policyApplyJSON
	if err := json.Unmarshal([]byte(out), &j); err != nil || code != 1 || j.Outcome != "partial" || j.Generation != 2 ||
		len(j.Servers) != 2 || *j.Servers[1].Generation != 1 || len(j.Failing) != 1 {
		t.Errorf("partial: exit %d %v %+v", code, err, j)
	}
	p = applyFixture(t)
	useEngine(t, &fakeEngine{st: appliedStatus()})
	out, _, code = p.run("--json", "policy", "apply", "--finish")
	j = policyApplyJSON{}
	if err := json.Unmarshal([]byte(out), &j); err != nil || code != 0 || !j.Changed || j.Generation != 2 {
		t.Errorf("applied: exit %d %v %+v", code, err, j)
	}
	p = applyFixture(t)
	useEngine(t, &fakeEngine{st: policyapply.Status{State: policyapply.StateDryRun}, plan: &listset.Plan{}})
	out, _, code = p.run("--json", "policy", "apply", "--finish", "--dry-run")
	var d map[string]any
	if err := json.Unmarshal([]byte(out), &d); err != nil || code != 0 || d["outcome"] != "dry-run" || d["dry_run"] != true || d["changed"] != false {
		t.Errorf("dry-run: exit %d %v %s", code, err, out)
	}
}

func TestFinishUsage(t *testing.T) {
	p := applyFixture(t)
	f := &fakeEngine{}
	useEngine(t, f)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"policy.json", "--finish"}, "apply --finish takes no file"},
		{[]string{"--finish", "--expect-generation", "1"}, "apply --finish takes no --expect-generation"},
		{[]string{"--finish", "--block-recent-senders"}, "apply --finish takes no --block-recent-senders"},
	} {
		out, errb, code := p.run(append([]string{"policy", "apply"}, c.args...)...)
		if code != 2 || out != "" || !strings.Contains(errb, c.want) || !strings.Contains(errb, "mashctl policy apply --finish") || f.calls != 0 {
			t.Errorf("%v: exit %d\n%s\n%s", c.args, code, out, errb)
		}
	}
}

func TestFinishServerReachesEngine(t *testing.T) {
	p := applyFixture(t)
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	delete(p.env, "MASH_SERVER")
	_, errb, code := p.run("--server", p.e.URL, "policy", "apply", "--finish")
	if code != 0 || f.cfg.URL != p.e.URL || f.cfg.Owner != "o" {
		t.Errorf("exit %d cfg %q %q: %s", code, f.cfg.URL, f.cfg.Owner, errb)
	}
	f.connErr = errors.New("no system account credentials")
	_, errb, code = p.run("--server", p.e.URL, "policy", "apply", "--finish")
	if code != 1 || !strings.Contains(errb, "cannot open the policy engine") {
		t.Errorf("connect failure: exit %d %s", code, errb)
	}
}
