//go:build policy

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
)

var emptyArgHint = regexp.MustCompile(`(?m): mashctl policy (plan|check|apply) $`)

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
			stdout: []string{"  tls://nats1:4222  generation 2", "applied: generation 2 is in force on 2 of 2 servers (was generation 1)\n"}},
		{name: "applied, probes not revoked", st: appliedStatus(), code: 0, outcome: "applied",
			err:    &engine.ProbesNotRevokedError{Credentials: []string{"UPUBONE"}, Err: fmt.Errorf("timed out")},
			stdout: []string{"applied: generation 2 is in force on 2 of 2 servers (was generation 1)\n"},
			stderr: []string{"warning: could not revoke the probe credentials: timed out; still live: UPUBONE\n"}},
		{name: "dry run", args: []string{"--dry-run"}, st: policyapply.Status{State: policyapply.StateDryRun}, code: 0,
			outcome: "dry-run", stdout: []string{"nothing was changed\n"}},
		{name: "nothing pending", err: fmt.Errorf("%w", policyapply.ErrNothingPending), code: 1, outcome: "refused",
			stderr: []string{"not applied: no generation is pending; nothing to finish\n"}},
		{name: "pending changed", err: fmt.Errorf("%w: generation 2 was pending, now generation 3", policyapply.ErrPendingChanged), code: 1, outcome: "conflict",
			stderr: []string{"not applied: the pending generation changed while finishing; nothing was changed\n"}},
		{name: "not stored", err: policyapply.ErrPendingNotStored, code: 1, outcome: "refused",
			stderr: []string{"not applied: the pending generation's file is not stored; nothing was changed\n",
				"hint: apply the file that made it: mashctl policy apply FILE\n"}},
		{name: "partial", st: partialStatus(), err: fmt.Errorf("%w: x", engine.ErrPending), code: 1, outcome: "partial",
			stderr: []string{"error: generation 2 reached 1 of 2 servers; it is pending\n",
				"  tls://nats1:4222  generation 2  enforces the new rules\n",
				"  tls://nats2:4222  generation 1  still on the old rules\n",
				"hint: when every server answers, finish it: mashctl policy apply --finish\n"}},
		{name: "generation moved", err: &policyapply.GenerationMovedError{InForce: 3}, code: 1, outcome: "conflict",
			stderr: []string{"not applied: generation 3 was finished by someone else; nothing was changed\nhint: see what is in force: mashctl policy show\n"}},
		{name: "expect generation moved", err: &policyapply.ExpectGenerationError{InForce: 3, Expected: 2}, code: 1, outcome: "conflict",
			stderr: []string{"not applied: generation 3 was finished by someone else; nothing was changed\nhint: see what is in force: mashctl policy show\n"}},
		{name: "refusals", err: &engine.Refusals{List: []listset.Refusal{{Stage: "check", Entry: "e", Reason: "r"}}}, code: 1,
			outcome: "refused", stderr: []string{"not applied: the pending generation is refused; nothing was changed\n  [check] e: r\n"}},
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
			if strings.Contains(c.name, "moved") || c.name == "refusals" {
				if c.name == "refusals" && strings.Contains(errb, "hint:") {
					t.Errorf("refusal has a hint but no file to check:\n%s", errb)
				}
				if !strings.HasSuffix(errb, "\n") {
					t.Errorf("stderr does not end in a newline: %q", errb)
				}
			}
			if emptyArgHint.MatchString(errb) {
				t.Errorf("a hint ends with a command and an empty file argument:\n%s", errb)
			}
			for _, l := range strings.Split(errb, "\n") {
				if len([]rune(l)) > 80 {
					t.Errorf("line over 80 columns (%d): %q", len([]rune(l)), l)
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
			if emptyArgHint.MatchString(out) {
				t.Errorf("json carries an empty-file hint: %s", out)
			}
		})
	}
}

func TestFinishJSONProbesWarning(t *testing.T) {
	p := applyFixture(t)
	pe := &engine.ProbesNotRevokedError{Credentials: []string{"UPUBONE"}, Err: errors.New("timed out")}
	useEngine(t, &fakeEngine{st: appliedStatus(), err: pe})
	out, _, code := p.run("--json", "policy", "apply", "--finish")
	var m struct {
		Outcome  string   `json:"outcome"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil || code != 0 || m.Outcome != "applied" ||
		len(m.Warnings) == 0 || m.Warnings[len(m.Warnings)-1] != "could not revoke the probe credentials: timed out; still live: UPUBONE" {
		t.Errorf("exit %d %v\n%s", code, err, out)
	}
}

func TestFinishJSONProbesWarningJoined(t *testing.T) {
	pe := &engine.ProbesNotRevokedError{Credentials: []string{"UPUBONE"}, Err: errors.New("timed out")}
	want := "could not revoke the probe credentials: timed out; still live: UPUBONE"
	p := applyFixture(t)
	useEngine(t, &fakeEngine{st: policyapply.Status{}, err: errors.Join(errors.New("boom"), pe)})
	out, errb, code := p.run("--json", "policy", "apply", "--finish")
	// with --json the failure is the {"error":...} object on stdout; the warning is on stderr (that the JSON error
	// object does not carry it is Codex M2 on #2360, known-0.6.3, and is not pinned here)
	if code != 1 || !strings.Contains(out, "apply failed: boom") || !strings.Contains(strings.Join(strings.Fields(errb), " "), "warning: "+want) {
		t.Errorf("failure + probes: exit %d\n%s\n%s", code, out, errb)
	}
	p = applyFixture(t)
	useEngine(t, &fakeEngine{st: partialStatus(), err: errors.Join(engine.ErrPending, pe)})
	out, errb, code = p.run("--json", "policy", "apply", "--finish")
	var m struct {
		Outcome  string   `json:"outcome"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil || code != 1 || m.Outcome != "partial" {
		t.Fatalf("partial + probes: exit %d %v\n%s\n%s", code, err, out, errb)
	}
	found := false
	for _, w := range m.Warnings {
		found = found || w == want
	}
	if !found {
		t.Errorf("JSON warnings lack the credentials: %v", m.Warnings)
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
		if code != 2 || out != "" || !strings.Contains(errb, c.want) || !strings.Contains(errb, "hint: mashctl policy apply --help") || f.calls != 0 {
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

// boundFixture is applyFixture with every endpoint bound, so a finish has no warning beside its answer.
func boundFixture(t *testing.T) *planFixture {
	t.Helper()
	p := applyFixture(t)
	for _, n := range strings.Fields(showEndpoints) {
		issuedAs(t, p.showEnv, n, 1)
	}
	return p
}

func TestFinishRaceFull(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		gen  float64
		was  float64
	}{
		{"expect", &policyapply.ExpectGenerationError{InForce: 3, Expected: 2}, 3, 2},
		{"moved", &policyapply.GenerationMovedError{InForce: 3}, 3, 0},
	} {
		p := boundFixture(t)
		useEngine(t, &fakeEngine{err: c.err})
		out, errb, code := p.run("policy", "apply", "--finish")
		want := "not applied: generation 3 was finished by someone else; nothing was changed\nhint: see what is in force: mashctl policy show\n"
		if code != 1 || out != "" || errb != want {
			t.Errorf("%s: exit %d\n%q\n%q", c.name, code, out, errb)
		}
		p = boundFixture(t)
		useEngine(t, &fakeEngine{err: c.err})
		out, _, code = p.run("--json", "policy", "apply", "--finish")
		var j map[string]any
		if err := json.Unmarshal([]byte(out), &j); err != nil || code != 1 || j["outcome"] != "conflict" || j["generation"] != c.gen ||
			j["was_generation"] != c.was || j["message"] != strings.TrimSuffix(strings.SplitN(want, "\n", 2)[0], "\n")[len("not applied: "):] {
			t.Errorf("%s json: exit %d %v %s", c.name, code, err, out)
		}
	}
}

func TestFinishWasGeneration(t *testing.T) {
	p := applyFixture(t)
	useEngine(t, &fakeEngine{st: appliedStatus()})
	out, _, code := p.run("--json", "policy", "apply", "--finish")
	var j policyApplyJSON
	if err := json.Unmarshal([]byte(out), &j); err != nil || code != 0 || j.Generation != 2 || j.WasGeneration != 1 {
		t.Errorf("exit %d %v %+v", code, err, j)
	}
}
