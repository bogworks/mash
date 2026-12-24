//go:build policy

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policycheck"
	"github.com/bogworks/mash/internal/policycutoff"
	"github.com/bogworks/mash/internal/policydoc"
	"github.com/bogworks/mash/internal/policylookback"
	"github.com/bogworks/mash/internal/policyserve"
	"github.com/bogworks/mash/internal/sap"
)

// fakeEngine stands in for engine.Session: it records what apply asked and answers as the test says.
type fakeEngine struct {
	st      policyapply.Status
	err     error
	connErr error
	calls   int
	fin     engine.FinishInput
	plan    *listset.Plan // what OnPlan is given by Finish
	in      engine.ApplyInput
	cfg     config.Config
	closed  bool
}

func (f *fakeEngine) Apply(_ context.Context, in engine.ApplyInput) (policyapply.Status, error) {
	f.calls++
	f.in = in
	return f.st, f.err
}

func (f *fakeEngine) Finish(_ context.Context, in engine.FinishInput) (policyapply.Status, error) {
	f.calls++
	f.fin = in
	if f.plan != nil && in.OnPlan != nil {
		in.OnPlan(*f.plan)
	}
	return f.st, f.err
}

func (f *fakeEngine) Close() { f.closed = true }

func useEngine(t *testing.T, f *fakeEngine) {
	t.Helper()
	old := policyConnect
	t.Cleanup(func() { policyConnect = old })
	policyConnect = func(_ context.Context, cfg config.Config) (applyEngine, error) {
		f.cfg = cfg
		if f.connErr != nil {
			return nil, f.connErr
		}
		return f, nil
	}
}

func up(n uint64) *uint64 { return &n }

// applyFixture is a plan fixture with generation 1 in force on two servers and planNewFile written as policy.json.
func applyFixture(t *testing.T) *planFixture {
	t.Helper()
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planNewFile)
	return p
}

func appliedStatus() policyapply.Status {
	return policyapply.Status{Generation: 2, State: policyapply.StateApplied, InForce: true,
		Servers: []policyapply.ServerGeneration{{Server: "tls://nats1:4222", Generation: up(2)}, {Server: "tls://nats2:4222", Generation: up(2)}},
		Proof:   &policyapply.Proof{ByApplied: []string{"tls://nats1:4222"}, ByStored: []string{"tls://nats2:4222"}}}
}

func partialStatus() policyapply.Status {
	return policyapply.Status{Generation: 2, State: policyapply.StatePartial,
		Servers: []policyapply.ServerGeneration{{Server: "tls://nats1:4222", Generation: up(2)}, {Server: "tls://nats2:4222", Generation: up(1)}},
		Failing: []policyapply.Failure{{Server: "tls://nats2:4222", Check: policyapply.CheckPush, Detail: "timed out after 10s"}}}
}

func TestApplyOutcomes(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		st       policyapply.Status
		err      error
		code     int
		stdout   []string // each in stdout
		stderr   []string // each in stderr
		lastLine string   // the last line of stdout, when set
		dry      bool
	}{
		{name: "applied", st: appliedStatus(), code: 0,
			stdout: []string{"  change  rule ops -> dev", "  tls://nats1:4222  generation 2  proved by the record it applies\n",
				"  tls://nats2:4222  generation 2  proved by the record it stores\n"},
			lastLine: "applied: generation 2 is in force on 2 of 2 servers (was generation 1)"},
		{name: "dry run", args: []string{"--dry-run"}, st: policyapply.Status{State: policyapply.StateDryRun}, code: 0, dry: true,
			stdout:   []string{"plan for owner o: generation 1 in force; this would be generation 2\n", "  add     rule dev -> ops (policy.json:3:11): mail\n"},
			lastLine: "nothing was changed"},
		{name: "nothing to apply", st: policyapply.Status{State: policyapply.StateRefused,
			Refusals: []listset.Refusal{{Stage: policyapply.StageUnchanged, Reason: "same content as generation 1 in force; nothing to apply"}}},
			err: &engine.Refusals{List: []listset.Refusal{{Stage: policyapply.StageUnchanged, Reason: "x"}}}, code: 0,
			lastLine: "nothing to apply: generation 1 is in force and matches policy.json"},
		{name: "expect generation (moved after the pre-check)", args: []string{"--expect-generation", "1"},
			err: &policyapply.ExpectGenerationError{Expected: 1, InForce: 3}, code: 1,
			stderr: []string{"not applied: generation 3 is in force, expected 1; nothing was changed\n",
				"hint: see what changed: mashctl policy plan policy.json\n"}},
		{name: "generation moved", err: &policyapply.GenerationMovedError{InForce: 3}, code: 1,
			stderr: []string{"not applied: generation 3 was applied by another run; nothing was changed\n"}},
		{name: "list set rewritten at the same generation", err: &policyapply.GenerationMovedError{InForce: 3, Rewritten: true}, code: 1,
			stderr: []string{"not applied: generation 3 changed during this apply; nothing was changed\n",
				"hint: mashctl policy apply policy.json\n"}},
		{name: "endpoint created during the apply", err: &engine.StaleListingError{Endpoints: []string{"o.dev.c"}}, code: 1,
			stderr: []string{"not applied: o.dev.c was created while this apply was being planned; nothing\n    was changed\n",
				"hint: mashctl policy apply policy.json\n"}},
		{name: "pending from another file", err: fmt.Errorf("%w: generation 2 is pending, not this content", policyapply.ErrPendingGeneration), code: 1,
			stderr: []string{"not applied: a generation is pending from another file; nothing was changed\n", "hint: finish it first: mashctl policy apply --finish\n"}},
		{name: "partial", st: partialStatus(), err: fmt.Errorf("%w: x", engine.ErrPending), code: 1,
			stderr: []string{"error: generation 2 reached 1 of 2 servers; it is pending\n",
				"  tls://nats1:4222  generation 2  enforces the new rules\n",
				"  tls://nats2:4222  generation 1  still on the old rules\n",
				"                    push: timed out after 10s\n",
				"hint: when every server answers, finish it: mashctl policy apply policy.json\n",
				"      or without the file: mashctl policy apply --finish\n"}},
		{name: "refusals", st: policyapply.Status{State: policyapply.StateRefused}, code: 1,
			err: &engine.Refusals{List: []listset.Refusal{{Stage: listset.StageCheck, Entry: "rule 1", Reason: "it reaches nobody"},
				{Stage: listset.StageSize, Entry: "account", Reason: "over the limit"}}},
			stderr: []string{"not applied: policy.json refused; nothing was changed\n", "  [check] rule 1: it reaches nobody\n", "  [size] account: over the limit\n"}},
		{name: "refusals with the long size and inbox reasons", st: policyapply.Status{State: policyapply.StateRefused}, code: 1,
			err: &engine.Refusals{List: longRefusals()},
			stderr: []string{"not applied: policy.json refused; nothing was changed\n", "  [size] sender o.ops.alice, server \"nats1\": its connect line would be 4300\n    bytes, over the 4096 byte limit (user JWT 3100 plus 1200 of options)\n",
				"  [inbox] inbox: o.dev.carol, o.dev.dave, o.dev.erin and 1 more: no inbox yet."}},
		{name: "engine failure", err: errors.New("the ledger is gone"), code: 1,
			stderr: []string{"error: apply failed: the ledger is gone\n"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := applyFixture(t)
			if c.name == "nothing to apply" {
				p.file("policy.json", planSameFile)
			}
			f := &fakeEngine{st: c.st, err: c.err}
			useEngine(t, f)
			out, errb, code := p.run(append([]string{"policy", "apply", "policy.json"}, c.args...)...)
			if code != c.code {
				t.Fatalf("exit %d, want %d\nstdout %s\nstderr %s", code, c.code, out, errb)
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
			if c.lastLine != "" {
				lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
				if got := lines[len(lines)-1]; got != c.lastLine {
					t.Errorf("last line %q, want %q", got, c.lastLine)
				}
			}
			if f.calls != 1 || !f.closed {
				t.Errorf("engine calls %d, closed %v", f.calls, f.closed)
			}
			if f.in.DryRun != c.dry {
				t.Errorf("DryRun = %v", f.in.DryRun)
			}
			for _, l := range strings.Split(out+errb, "\n") {
				// standing order 18: no line passes 80 columns; a command or JSON to paste stays on one line.
				if strings.HasPrefix(l, "  mashctl ") || strings.HasPrefix(l, "  {") {
					continue
				}
				if len([]rune(l)) > 80 {
					t.Errorf("line of %d columns: %q", len([]rune(l)), l)
				}
			}
		})
	}
}

// REQ-011: an apply whose record no server applied names the likely cause, the repair and the order of it, and never
// says a server enforces the new rules.
func TestApplyRejectedByEveryServer(t *testing.T) {
	p := applyFixture(t)
	st := partialStatus()
	st.Rejected = &policyapply.PartialWriteError{KeptPrevious: true, NotTook: map[string]string{
		"tls://nats1:4222": "applies another record (jti ABCDEFGH)", "tls://nats2:4222": "applies another record (jti ABCDEFGH)"}}
	useEngine(t, &fakeEngine{st: st, err: fmt.Errorf("%w: x", engine.ErrPending)})
	_, errb, code := p.run("policy", "apply", "policy.json")
	if code != 1 || strings.Contains(errb, "enforces the new rules") {
		t.Fatalf("exit %d:\n%s", code, errb)
	}
	for _, want := range []string{
		"error: no server applied the account record mashctl pushed; it is not in force\n",
		"  tls://nats1:4222  still applies the record before this write\n",
		"  tls://nats2:4222  still applies the record before this write\n",
		"  the likely cause: the key in the key store is not the operator key\n",
		"  do not restart a server before the repair: it would load that record\n  and refuse every endpoint of the account\n",
		"operator.nk\n  with the operator key\nhint: mashctl policy apply policy.json\n",
	} {
		if !strings.Contains(errb, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errb)
		}
	}
	out, _, code := p.run("policy", "apply", "policy.json", "--json")
	if code != 1 || !strings.Contains(out, "do not restart a server before the repair") {
		t.Errorf("exit %d: %s", code, out)
	}
	// The command again keeps the flags the person gave.
	_, errb, _ = p.run("policy", "apply", "policy.json", "--block-recent-senders", "--detail")
	if got := strings.Join(strings.Fields(strings.ReplaceAll(errb, "\\\n", " ")), " "); !strings.HasSuffix(got,
		"hint: mashctl policy apply policy.json --block-recent-senders --detail") {
		t.Errorf("hint does not keep the flags:\n%s", errb)
	}
}

// The --json of a push no server applied tells what its proof found, not what the gate saw before it.
func TestApplyRejectedJSONIsTheProof(t *testing.T) {
	p := applyFixture(t)
	st := partialStatus() // the gate: nats1 on generation 2, nats2 on 1 and failing
	st.Proof = &policyapply.Proof{ByApplied: []string{"tls://nats1:4222"}}
	const applies, stores = "applies another record (jti ABCDEFGH)", "has not loaded the account, and a stored record is not the pushed one"
	st.Rejected = &policyapply.PartialWriteError{KeptPrevious: true, KeptGeneration: up(1), Took: []string{"tls://nats4:4222"},
		NotTook: map[string]string{"tls://nats1:4222": applies, "tls://nats3:4222": stores}}
	useEngine(t, &fakeEngine{st: st, err: fmt.Errorf("%w: x", engine.ErrPending)})
	out, _, _ := p.run("policy", "apply", "policy.json", "--json")
	var got policyApplyJSON
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	wantServers := []applyServerJSON{{Server: "tls://nats1:4222", Generation: up(1)}, {Server: "tls://nats3:4222"},
		{Server: "tls://nats4:4222", Generation: up(2), Proved: true}}
	if !reflect.DeepEqual(got.Servers, wantServers) {
		t.Errorf("servers = %s", out)
	}
	wantFailing := []policyapply.Failure{{Server: "tls://nats1:4222", Check: policyapply.CheckProof, Detail: applies},
		{Server: "tls://nats3:4222", Check: policyapply.CheckProof, Detail: stores}}
	if !reflect.DeepEqual(got.Failing, wantFailing) {
		t.Errorf("failing = %+v", got.Failing)
	}
}

// The command to run again keeps the --expect-generation the person gave, so the retry refuses what the first run
// would have; one the person did not give is not added.
func TestApplyRetryKeepsExpectGeneration(t *testing.T) {
	rejected := partialStatus()
	rejected.Rejected = &policyapply.PartialWriteError{KeptPrevious: true, NotTook: map[string]string{
		"tls://nats1:4222": "applies another record (jti ABCDEFGH)"}}
	const cmd = "mashctl policy apply policy.json"
	for _, c := range []struct {
		name string
		st   policyapply.Status
		json bool
	}{{"rejected", rejected, false}, {"rejected", rejected, true}, {"partial", partialStatus(), false}} {
		for _, given := range []bool{true, false} {
			p := applyFixture(t)
			useEngine(t, &fakeEngine{st: c.st, err: fmt.Errorf("%w: x", engine.ErrPending)})
			args := []string{"policy", "apply", "policy.json"}
			if given {
				args = append(args, "--expect-generation=1")
			}
			if c.json {
				args = append(args, "--json")
			}
			out, errb, code := p.run(args...)
			got := errb
			if c.json {
				got = out
			}
			if code != 1 || !strings.Contains(got, cmd) || strings.Contains(got, cmd+" --expect-generation 1") != given {
				t.Errorf("%s json %v given %v: exit %d:\n%s", c.name, c.json, given, code, got)
			}
		}
	}
}

func TestApplyPassesTheFile(t *testing.T) {
	p := applyFixture(t)
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	_, errb, code := p.run("policy", "apply", "policy.json", "--expect-generation=1")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if string(f.in.Received) != planNewFile || f.in.ListSet.Owner != "o" || len(f.in.ListSet.Rules) == 0 {
		t.Errorf("input: %q %+v", f.in.Received, f.in.ListSet)
	}
	if f.in.ExpectGeneration == nil || *f.in.ExpectGeneration != 1 || f.in.DryRun {
		t.Errorf("expect %v dry %v", f.in.ExpectGeneration, f.in.DryRun)
	}
	if f.cfg.Owner != "o" || f.cfg.URL != p.e.URL {
		t.Errorf("cfg %q %q", f.cfg.Owner, f.cfg.URL)
	}
	// --server reaches the engine's configuration; no expectation is nil
	delete(p.env, "MASH_SERVER")
	_, errb, code = p.run("--server", p.e.URL, "policy", "apply", "policy.json")
	if code != 0 || f.cfg.URL != p.e.URL {
		t.Errorf("--server: exit %d cfg %q: %s", code, f.cfg.URL, errb)
	}
	if f.in.ExpectGeneration == nil || *f.in.ExpectGeneration != 1 {
		t.Errorf("expect = %v, want the generation in force", f.in.ExpectGeneration)
	}
}

// A changing apply without --expect-generation holds the engine to the generation it planned from, so a newer
// one is a conflict and the cutoff and look-back stops are not skipped.
func TestApplyAutoExpectGeneration(t *testing.T) {
	// (a) no flag, changing apply: the engine gets the generation in force
	p := applyFixture(t)
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	if _, errb, code := p.run("policy", "apply", "policy.json"); code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if f.in.ExpectGeneration == nil || *f.in.ExpectGeneration != 1 {
		t.Errorf("no flag: expect = %v, want 1", f.in.ExpectGeneration)
	}

	// (b) the engine answers the conflict: the text does not claim a flag
	f = &fakeEngine{err: &policyapply.ExpectGenerationError{Expected: 1, InForce: 3}}
	useEngine(t, f)
	out, errb, code := p.run("policy", "apply", "policy.json")
	want := "not applied: generation 3 is in force, not the planned 1; nothing was changed\n" +
		"hint: mashctl policy plan policy.json\n"
	// the plan and the limits warning come first; the conflict is the end of stderr
	if code != 1 || !strings.HasSuffix(errb, want) || strings.Contains(out, "applied:") {
		t.Errorf("conflict: exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	out, errb, code = p.run("policy", "apply", "policy.json", "--json")
	var m struct {
		Outcome    string `json:"outcome"`
		Generation uint64 `json:"generation"`
		Message    string `json:"message"`
	}
	if code != 1 || json.Unmarshal([]byte(out), &m) != nil || m.Outcome != "conflict" || m.Generation != 3 ||
		m.Message != "generation 3 is in force, not the planned 1; nothing was changed" {
		t.Errorf("conflict --json: exit %d: %s %s", code, out, errb)
	}

	// (c) the flag given: the person's value and the old wording
	// (the stale one is answered before the engine; see TestApplyStaleExpectComesFirst)
	f = &fakeEngine{err: &policyapply.ExpectGenerationError{Expected: 1, InForce: 3}}
	useEngine(t, f)
	_, errb, code = p.run("policy", "apply", "policy.json", "--expect-generation", "1")
	if code != 1 || f.in.ExpectGeneration == nil || *f.in.ExpectGeneration != 1 ||
		!strings.Contains(errb, "generation 3 is in force, expected 1") ||
		!strings.Contains(errb, "hint: see what changed: mashctl policy plan policy.json") {
		t.Errorf("flag: exit %d, expect %v\n%s", code, f.in.ExpectGeneration, errb)
	}

	// (d) a dry run does not set it
	f = &fakeEngine{st: policyapply.Status{State: policyapply.StateDryRun}}
	useEngine(t, f)
	if _, errb, code = p.run("policy", "apply", "policy.json", "--dry-run"); code != 0 || f.in.ExpectGeneration != nil {
		t.Errorf("dry run: exit %d, expect %v\n%s", code, f.in.ExpectGeneration, errb)
	}
}

// An unchanged file is pinned too: another apply may move the generation before the engine runs, and the
// recent-mail cutoff was judged against the planned one.
func TestApplyUnchangedFilePinsPlannedGeneration(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planSameFile)
	f := &fakeEngine{err: &policyapply.ExpectGenerationError{Expected: 1, InForce: 3}}
	useEngine(t, f)
	_, errb, code := p.run("policy", "apply", "policy.json")
	want := "not applied: generation 3 is in force, not the planned 1; nothing was changed\n" +
		"hint: mashctl policy plan policy.json\n"
	if code != 1 || f.calls != 1 || f.in.ExpectGeneration == nil || *f.in.ExpectGeneration != 1 || !strings.HasSuffix(errb, want) {
		t.Errorf("exit %d, calls %d, expect %v\n%s", code, f.calls, f.in.ExpectGeneration, errb)
	}
	out, errb, code := p.run("policy", "apply", "policy.json", "--json")
	var m struct {
		Outcome    string `json:"outcome"`
		Generation uint64 `json:"generation"`
	}
	if code != 1 || json.Unmarshal([]byte(out), &m) != nil || m.Outcome != "conflict" || m.Generation != 3 {
		t.Errorf("--json: exit %d: %s %s", code, out, errb)
	}

	// nothing in force: the pin is generation 0, and a generation that appears is a conflict
	p = newPlanFixture(t)
	p.state(0, 0, "")
	p.answering("nats1", "nats2")
	p.file("policy.json", planSameFile)
	f = &fakeEngine{err: &policyapply.ExpectGenerationError{Expected: 0, InForce: 1}}
	useEngine(t, f)
	_, errb, code = p.run("policy", "apply", "policy.json")
	if code != 1 || f.in.ExpectGeneration == nil || *f.in.ExpectGeneration != 0 ||
		!strings.Contains(errb, "generation 1 is in force, not the planned 0") {
		t.Errorf("nothing in force: exit %d, expect %v\n%s", code, f.in.ExpectGeneration, errb)
	}
}

func TestApplyInvalidFile(t *testing.T) {
	p := applyFixture(t)
	p.file("bad.json", `{"schema":"mash.groups/1","owner":"o","rules":[{"verb":["mail"],"from":"ops","to":"dev"}]}`)
	f := &fakeEngine{}
	useEngine(t, f)
	out, errb, code := p.run("policy", "apply", "bad.json")
	if code != 1 || f.calls != 0 || !strings.Contains(errb, "bad.json:") || !strings.Contains(out, "bad.json: invalid") {
		t.Errorf("exit %d calls %d\n%s\n%s", code, f.calls, out, errb)
	}
	out, _, code = p.run("policy", "apply", "bad.json", "--json")
	var m map[string]any
	if code != 1 || json.Unmarshal([]byte(out), &m) != nil || m["outcome"] != "refused" || m["valid"] != false {
		t.Errorf("--json exit %d: %s", code, out)
	}
	_, errb, code = p.run("policy", "apply", "nope.json")
	if code != 1 || !strings.Contains(errb, "cannot read nope.json") {
		t.Errorf("exit %d %q", code, errb)
	}
}

func TestApplyEngineWontOpen(t *testing.T) {
	p := applyFixture(t)
	f := &fakeEngine{connErr: errors.New("no system account credentials")}
	useEngine(t, f)
	_, errb, code := p.run("policy", "apply", "policy.json")
	if code != 1 || !strings.Contains(unfold(errb), "error: cannot open the policy engine: no system account credentials; nothing was changed\n") {
		t.Errorf("exit %d %q", code, errb)
	}
}

func TestApplyUsage(t *testing.T) {
	p := applyFixture(t)
	f := &fakeEngine{}
	useEngine(t, f)
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "error: apply needs a policy file"},
		{[]string{"a.json", "b.json"}, "error: apply takes one file"},
		{[]string{"policy.json", "--bogus"}, "unknown flag --bogus"},
		{[]string{"policy.json", "--expect-generation"}, "--expect-generation needs a generation number"},
		{[]string{"policy.json", "--expect-generation", "two"}, `--expect-generation takes a generation number, not "two"`},
	} {
		out, errb, code := p.run(append([]string{"policy", "apply"}, c.args...)...)
		if code != 2 || out != "" || !strings.Contains(errb, c.want) || f.calls != 0 {
			t.Errorf("%v: exit %d\n%s\n%s", c.args, code, out, errb)
		}
	}
	// an unknown command: the group's help is the hint
	_, errb, code := p.run("policy", "nope")
	if code != 2 || errb != "error: unknown command \"nope\"\nhint: mashctl policy --help\n" {
		t.Errorf("exit %d %q", code, errb)
	}
	out, _, code := p.run("policy", "--help")
	if code != 0 || !strings.Contains(out, "mashctl policy apply FILE [--dry-run] [--block-recent-senders]") {
		t.Errorf("usage:\n%s", out)
	}
}

func TestApplyJSONShape(t *testing.T) {
	cases := []struct {
		name    string
		st      policyapply.Status
		err     error
		code    int
		outcome string
	}{
		{"applied", appliedStatus(), nil, 0, "applied"},
		{"partial", partialStatus(), engine.ErrPending, 1, "partial"},
		{"refused", policyapply.Status{}, &engine.Refusals{List: []listset.Refusal{{Stage: "check", Entry: "e", Reason: "r"}}}, 1, "refused"},
		{"conflict", policyapply.Status{}, &policyapply.GenerationMovedError{InForce: 3}, 1, "conflict"},
		{"expect", policyapply.Status{}, &policyapply.ExpectGenerationError{Expected: 2, InForce: 1}, 1, "conflict"},
		{"nothing to apply", policyapply.Status{}, &engine.Refusals{List: []listset.Refusal{{Stage: policyapply.StageUnchanged}}}, 0, "applied"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := applyFixture(t)
			useEngine(t, &fakeEngine{st: c.st, err: c.err})
			out, errb, code := p.run("policy", "apply", "policy.json", "--json")
			if code != c.code || errb != "" {
				t.Fatalf("exit %d\n%s\n%s", code, out, errb)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil {
				t.Fatalf("not one JSON object: %v: %q", err, out)
			}
			if m["outcome"] != c.outcome || m["file"] != "policy.json" {
				t.Errorf("outcome %v: %v", m["outcome"], m)
			}
			for _, k := range []string{"servers", "cut_off", "refusals", "failing"} {
				if _, ok := m[k].([]any); !ok {
					t.Errorf("%s is %v, want an array", k, m[k])
				}
			}
			if c.name == "partial" {
				sv := m["servers"].([]any)
				if len(sv) != 2 || sv[1].(map[string]any)["generation"] != float64(1) || sv[1].(map[string]any)["proved"] != false {
					t.Errorf("servers: %v", sv)
				}
				if f := m["failing"].([]any); len(f) != 1 {
					t.Errorf("failing: %v", f)
				}
			}
			if c.name == "applied" && (m["changed"] != true || m["generation"] != float64(2) || m["was_generation"] != float64(1)) {
				t.Errorf("applied: %v", m)
			}
			if c.name == "nothing to apply" && (m["nothing_to_apply"] != true || m["changed"] != false) {
				t.Errorf("unchanged: %v", m)
			}
		})
	}
	// dry run: the plan, with its own outcome, and nothing but one object
	p := applyFixture(t)
	useEngine(t, &fakeEngine{st: policyapply.Status{State: policyapply.StateDryRun}})
	out, _, code := p.run("policy", "apply", "policy.json", "--dry-run", "--json")
	var m map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &m) != nil || m["outcome"] != "dry-run" || m["dry_run"] != true || m["generation_next"] != float64(2) {
		t.Errorf("dry run exit %d: %s", code, out)
	}
}

func TestApplyCutoffStopWraps(t *testing.T) {
	a := func(s string) sap.Address {
		x, err := sap.ParseAddress(s)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	mail := []listset.Verb{listset.Mail}
	low := &policycheck.Lowering{
		File:  listset.GroupFile{Owner: "o", Rules: []listset.FileRule{{Verbs: mail, From: "dev", To: "ops", Effect: listset.Deny}}},
		Rules: []policycheck.EntryPos{{Line: 5, Col: 5, Note: strings.Repeat("why ", 25)[:99] + "."}},
	}
	next := listset.ListSet{Owner: "o", Rules: []listset.GroupRule{{From: "o.dev", To: "o.ops", Verbs: mail, Effect: listset.Deny}}}
	file := "/home/someone/work/projects/mash/policies/production/owner-policy.json"
	var out, errb bytes.Buffer
	v := &applyView{file: file, clean: file, was: 1, next: next, loc: newEntryLocator(low), stdout: &out, stderr: &errb}
	cuts := []policycutoff.Cut{{From: a("o.dev.bob"), To: a("o.ops.alice"), Count: 9, Reason: "no rule lets dev mail ops"}}
	if code := v.cutStop(cuts); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(errb.String(), "hint: the deny rule at") {
		t.Fatalf("no deny hint:\n%s", errb.String())
	}
	// from the first hint on; the headline is not this change's
	_, hints, _ := strings.Cut(errb.String(), "\nhint: ")
	for _, l := range strings.Split("hint: "+hints, "\n") {
		if strings.HasPrefix(l, "  mashctl ") || strings.HasPrefix(l, "  {") {
			continue // the command and the JSON to paste stay on one line
		}
		if len(l) > 80 {
			t.Errorf("%d columns: %q", len(l), l)
		}
	}
}

func TestApplyCutoffStop(t *testing.T) {
	addr := func(s string) sap.Address {
		a, err := sap.ParseAddress(s)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	cuts := []policycutoff.Cut{{From: addr("o.dev.bob"), To: addr("o.ops.alice"), Count: 9, Reason: "no rule lets dev mail ops"}}
	var out, errb bytes.Buffer
	v := &applyView{file: "policy.json", clean: "policy.json", was: 1, next: listset.ListSet{Owner: "o"}, stdout: &out, stderr: &errb}
	if code := v.cutStop(cuts); code != 1 || out.Len() != 0 {
		t.Fatalf("exit %d, stdout %q", code, out.String())
	}
	want := `not applied: 1 pair mailed within 7 days would lose mail; nothing was changed
  o.dev.bob -> o.ops.alice    9 messages; no rule lets dev mail ops
hint: to keep that mail, add this to "exceptions" in policy.json:
  { "from": "o.dev.bob", "to": "o.ops.alice", "effect": "allow" }
hint: to cut it off anyway, run:
  mashctl policy apply policy.json --block-recent-senders
`
	if errb.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", errb.String(), want)
	}
	// --json
	out.Reset()
	v.jsonOut = true
	var m struct {
		Outcome string       `json:"outcome"`
		CutOff  []planCutoff `json:"cut_off"`
	}
	if code := v.cutStop(cuts); code != 1 || json.Unmarshal(out.Bytes(), &m) != nil || m.Outcome != "refused" || len(m.CutOff) != 1 || m.CutOff[0].Messages != 9 {
		t.Errorf("--json exit %d: %s", code, out.String())
	}
	// after going on, the pairs are named and the mail stays
	out.Reset()
	errb.Reset()
	v.jsonOut = false
	if code := v.applied(appliedStatus(), cuts); code != 0 {
		t.Fatal(code)
	}
	got := out.String()
	for _, w := range []string{"cut off: o.dev.bob -> o.ops.alice, mail; its 9 messages stay\n  in o.ops.alice's mailbox\n", "applied: generation 2 is in force on 2 of 2 servers (was generation 1)\n"} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

// planCutFile: ops may only prompt dev, so mail of ops to dev, open in generation 1, is cut.
const planCutFile = `{"schema":"mash.groups/1","owner":"o",
 "rules":[{"verbs":["prompt"],"from":"ops","to":"dev"}],
 "exceptions":[]}`

// withLookBack makes the look-back read res, as the stored mail.
func withLookBack(t *testing.T, res policylookback.Result) {
	t.Helper()
	old := policyLookBack
	t.Cleanup(func() { policyLookBack = old })
	policyLookBack = func(context.Context, policylookback.Inspector, []sap.Address, time.Time) (policylookback.Result, error) {
		return res, nil
	}
}

func cutMail(t *testing.T) policylookback.Result {
	t.Helper()
	a := func(s string) sap.Address {
		x, err := sap.ParseAddress(s)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	return policylookback.Result{Pairs: []policylookback.Pair{{From: a("o.ops.dave"), To: a("o.dev.bob"), Count: 3, Newest: time.Now()}}}
}

// F1 (REQ-008): a run that only finishes a pending generation does not stop on the cutoff again.
func TestApplyFinishingPendingSkipsCutoff(t *testing.T) {
	p := applyFixture(t)
	p.file("cut.json", planCutFile)
	withLookBack(t, cutMail(t))
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	_, errb, code := p.run("policy", "apply", "cut.json")
	if code != 1 || f.calls != 0 || !strings.Contains(errb, "would lose mail") {
		t.Fatalf("without a pending generation the cutoff stops: exit %d, calls %d\n%s", code, f.calls, errb)
	}
	// generation 2 is pending, made from this same file
	p = newPlanFixture(t)
	p.state(1, 2, "")
	p.answering("nats1", "nats2")
	p.file("cut.json", planCutFile)
	gf := showGroupFile()
	gf.Rules = []listset.FileRule{{Verbs: []listset.Verb{listset.Prompt}, From: "ops", To: "dev"}}
	gf.Exceptions = nil
	ls, err := listset.Lower(gf, strings.Fields(showEndpoints))
	if err != nil {
		t.Fatal(err)
	}
	ls.Base = 1
	unlock, err := p.ledger.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = p.ledger.SetPendingJWT(listset.Record{Generation: 2, Received: listset.Digest{4}, Content: listset.DigestListSet(ls), Signed: listset.Digest{6}}, p.jwtFor(2))
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	out, errb, code := p.run("policy", "apply", "cut.json")
	if code != 0 || f.calls != 1 || !strings.Contains(out, "applied: generation 2") {
		t.Fatalf("finishing a pending generation: exit %d, calls %d\n%s\n%s", code, f.calls, out, errb)
	}
}

// F2: a refused plan stops in mashctl; the engine is never called, and --json prints JSON.
func TestApplyRefusedPlanNeverCallsEngine(t *testing.T) {
	p := applyFixture(t)
	p.withLimits(listset.ServerLimits{Server: "nats1", MaxConnectLine: 300, MaxAccountJWT: 1 << 20})
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	_, errb, code := p.run("policy", "apply", "policy.json")
	if code != 1 || f.calls != 0 || f.cfg.Owner != "" || !strings.Contains(errb, "connect line") {
		t.Fatalf("exit %d, calls %d\n%s", code, f.calls, errb)
	}
	out, _, code := p.run("policy", "apply", "policy.json", "--json")
	var m map[string]any
	if code != 1 || f.calls != 0 || json.Unmarshal([]byte(out), &m) != nil || m["outcome"] != "refused" || m["refused"] != nil {
		t.Fatalf("--json: exit %d, calls %d: %s", code, f.calls, out)
	}
	if rs, _ := m["refusals"].([]any); len(rs) == 0 || rs[0].(map[string]any)["stage"] != "size" ||
		rs[0].(map[string]any)["entry"] == "" || rs[0].(map[string]any)["reason"] == "" {
		t.Errorf("refusals: %v", m["refusals"])
	}
}

// F2: every --json answer of a dry run is JSON, with the engine answering in any way.
func TestApplyDryRunJSONAlways(t *testing.T) {
	p := applyFixture(t)
	for _, st := range []policyapply.Status{{State: policyapply.StateDryRun}, {State: policyapply.StateUnchanged}} {
		useEngine(t, &fakeEngine{st: st})
		out, _, code := p.run("policy", "apply", "policy.json", "--dry-run", "--json")
		var m map[string]any
		if json.Unmarshal([]byte(out), &m) != nil || m["outcome"] == nil {
			t.Errorf("state %q: exit %d, not JSON: %q", st.State, code, out)
		}
	}
}

// F3: a look-back that could not read all stored mail warns and the apply goes on; it never stops it.
func TestApplyLookBackIncomplete(t *testing.T) {
	p := applyFixture(t)
	a, err := sap.ParseAddress("o.dev.bob")
	if err != nil {
		t.Fatal(err)
	}
	withLookBack(t, policylookback.Result{Capped: true,
		Unreadable: []policylookback.Unreadable{{Address: a, Err: errors.New("no stream")}}})
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	_, errb, code := p.run("policy", "apply", "policy.json")
	if code != 0 || f.calls != 1 ||
		!strings.Contains(errb, "warning: look-back incomplete: could not read mailbox o.dev.bob") ||
		!strings.Contains(errb, "warning: look-back incomplete: a mailbox held more") ||
		strings.Contains(errb, "not applied") {
		t.Fatalf("exit %d, calls %d\n%s", code, f.calls, errb)
	}
	f.calls = 0
	out, _, code := p.run("policy", "apply", "policy.json", "--json")
	var m struct {
		Outcome  string   `json:"outcome"`
		Warnings []string `json:"warnings"`
	}
	if code != 0 || f.calls != 1 || json.Unmarshal([]byte(out), &m) != nil || m.Outcome != "applied" {
		t.Fatalf("--json: exit %d, calls %d: %s", code, f.calls, out)
	}
	all := strings.Join(m.Warnings, "\n")
	if !strings.Contains(all, "look-back incomplete: could not read mailbox o.dev.bob") ||
		!strings.Contains(all, "look-back incomplete: a mailbox held more") {
		t.Errorf("--json warnings: %v", m.Warnings)
	}
	// the dry run only prints the plan
	if _, _, code := p.run("policy", "apply", "policy.json", "--dry-run"); code != 0 {
		t.Errorf("dry run exit %d", code)
	}
}

// ADR 0232: a stale --expect-generation is answered before the plan, the file's refusals and the cutoff stop: the
// engine and the plan are not run. A matching one goes on; --expect-generation 0 matches nothing in force.
func TestApplyStaleExpectComesFirst(t *testing.T) {
	p := applyFixture(t)
	p.file("cut.json", planCutFile)
	p.file("bad.json", `{"rules": 7}`)
	withLookBack(t, cutMail(t))
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	for _, file := range []string{"cut.json", "bad.json"} {
		out, errb, code := p.run("policy", "apply", file, "--expect-generation", "5")
		want := "not applied: generation 1 is in force, expected 5; nothing was changed\n" +
			"hint: see what changed: mashctl policy plan " + file + "\n"
		if code != 1 || f.calls != 0 || errb != want || out != "" {
			t.Errorf("%s: exit %d, calls %d\nstdout %q\nstderr %q", file, code, f.calls, out, errb)
		}
		out, _, code = p.run("policy", "apply", file, "--expect-generation", "5", "--json")
		var m struct {
			Outcome    string `json:"outcome"`
			Generation uint64 `json:"generation"`
		}
		if code != 1 || f.calls != 0 || json.Unmarshal([]byte(out), &m) != nil || m.Outcome != "conflict" || m.Generation != 1 {
			t.Errorf("%s --json: exit %d, calls %d: %s", file, code, f.calls, out)
		}
	}
	// a file the plan refuses, with a stale expectation: the conflict, not the refusal
	p.withLimits(listset.ServerLimits{Server: "nats1", MaxConnectLine: 300, MaxAccountJWT: 1 << 20})
	_, errb, code := p.run("policy", "apply", "policy.json", "--expect-generation", "5")
	if code != 1 || f.calls != 0 || !strings.Contains(errb, "expected 5") ||
		strings.Contains(errb, "connect line") {
		t.Errorf("plan refusal: exit %d, calls %d\n%s", code, f.calls, errb)
	}
}

// ADR 0232: the stale expectation wins over a file that cannot be read; a matching one gets the plain file error.
func TestApplyStaleExpectBeatsMissingFile(t *testing.T) {
	p := applyFixture(t)
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	out, errb, code := p.run("policy", "apply", "missing.json", "--expect-generation", "5")
	if code != 1 || f.calls != 0 || out != "" || !strings.Contains(errb, "generation 1 is in force, expected 5") ||
		strings.Contains(errb, "cannot read") {
		t.Errorf("stale: exit %d, calls %d\nstdout %q\nstderr %q", code, f.calls, out, errb)
	}
	out, _, code = p.run("policy", "apply", "missing.json", "--expect-generation", "5", "--json")
	var m struct {
		Outcome string `json:"outcome"`
	}
	if code != 1 || f.calls != 0 || json.Unmarshal([]byte(out), &m) != nil || m.Outcome != "conflict" {
		t.Errorf("stale --json: exit %d, calls %d: %s", code, f.calls, out)
	}
	_, errb, code = p.run("policy", "apply", "missing.json", "--expect-generation", "1")
	if code != 1 || f.calls != 0 || !strings.Contains(errb, "cannot read missing.json") {
		t.Errorf("matching: exit %d, calls %d\n%s", code, f.calls, errb)
	}
}

func TestApplyMatchingExpectProceeds(t *testing.T) {
	p := applyFixture(t)
	p.file("cut.json", planCutFile)
	withLookBack(t, cutMail(t))
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	// the expectation holds: the cutoff stop still comes, and the engine is not called
	_, errb, code := p.run("policy", "apply", "cut.json", "--expect-generation", "1")
	if code != 1 || f.calls != 0 || !strings.Contains(errb, "would lose mail") {
		t.Errorf("cutoff: exit %d, calls %d\n%s", code, f.calls, errb)
	}
	// the expectation holds: the plan prints and the engine gets it
	out, errb, code := p.run("policy", "apply", "policy.json", "--expect-generation", "1")
	if code != 0 || f.calls != 1 || *f.in.ExpectGeneration != 1 || !strings.Contains(out, "plan for owner o") {
		t.Errorf("proceeds: exit %d, calls %d\n%s\n%s", code, f.calls, out, errb)
	}
}

func TestApplyExpectZeroWithNothingInForce(t *testing.T) {
	p := newPlanFixture(t)
	p.state(0, 0, policyapply.StateApplied)
	p.answering("nats1", "nats2")
	p.file("policy.json", planNewFile)
	f := &fakeEngine{st: appliedStatus()}
	useEngine(t, f)
	out, errb, code := p.run("policy", "apply", "policy.json", "--expect-generation", "0")
	if code != 0 || f.calls != 1 || f.in.ExpectGeneration == nil || *f.in.ExpectGeneration != 0 {
		t.Fatalf("exit %d, calls %d\n%s\n%s", code, f.calls, out, errb)
	}
	// and a stale one says no policy is in force
	f.calls = 0
	_, errb, code = p.run("policy", "apply", "policy.json", "--expect-generation", "2")
	if code != 1 || f.calls != 0 || !strings.Contains(errb, "no policy is in force, expected 2") {
		t.Errorf("stale: exit %d, calls %d\n%s", code, f.calls, errb)
	}
}

// F4: the finish hint keeps --block-recent-senders; a failure to revoke the probes on an applied run is a warning.
func TestApplyHintAndRevokeWarning(t *testing.T) {
	p := applyFixture(t)
	withLookBack(t, policylookback.Result{})
	useEngine(t, &fakeEngine{st: partialStatus(), err: engine.ErrPending})
	_, errb, code := p.run("policy", "apply", "policy.json", "--block-recent-senders")
	if code != 1 || !strings.Contains(errb, "finish it: mashctl policy apply policy.json --block-recent-senders") {
		t.Errorf("partial hint: exit %d\n%s", code, errb)
	}
	pe := &engine.ProbesNotRevokedError{Credentials: []string{"UPUBONE", "UPUBTWO"}, Err: errors.New("timed out")}
	useEngine(t, &fakeEngine{st: appliedStatus(), err: pe})
	out, errb, code := p.run("policy", "apply", "policy.json")
	if code != 0 || strings.Contains(errb, "apply failed") || !strings.Contains(out, "applied: generation 2") ||
		!strings.Contains(errb, "warning: could not revoke the probe credentials: timed out; still live:\n    UPUBONE, UPUBTWO\n") {
		t.Errorf("revoke error: exit %d\n%s\n%s", code, out, errb)
	}
	// joined onto a nil-free apply error list, the result is the same
	useEngine(t, &fakeEngine{st: appliedStatus(), err: errors.Join(pe)})
	_, errb, code = p.run("policy", "apply", "policy.json")
	if code != 0 || !strings.Contains(errb, "UPUBTWO") {
		t.Errorf("joined alone: exit %d\n%s", code, errb)
	}
	// the credentials are in the JSON warnings too
	useEngine(t, &fakeEngine{st: appliedStatus(), err: pe})
	out, _, code = p.run("--json", "policy", "apply", "policy.json")
	var m struct {
		Outcome  string   `json:"outcome"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil || code != 0 || m.Outcome != "applied" || len(m.Warnings) == 0 ||
		m.Warnings[len(m.Warnings)-1] != "could not revoke the probe credentials: timed out; still live: UPUBONE, UPUBTWO" {
		t.Errorf("json: exit %d %v %s", code, err, out)
	}
	// another error joined with it still wins
	useEngine(t, &fakeEngine{st: appliedStatus(), err: errors.Join(&policyapply.GenerationMovedError{InForce: 3}, pe)})
	_, errb, code = p.run("policy", "apply", "policy.json")
	if code != 1 || !strings.Contains(errb, "generation 3 was applied by another run") || !strings.Contains(errb, "UPUBTWO") {
		t.Errorf("moved + probes: exit %d\n%s", code, errb)
	}
	useEngine(t, &fakeEngine{st: appliedStatus(), err: errors.Join(&engine.Refusals{List: []listset.Refusal{{Stage: "check", Entry: "e", Reason: "r"}}}, pe)})
	_, errb, code = p.run("policy", "apply", "policy.json")
	if code != 1 || !strings.Contains(errb, "[check] e: r") || !strings.Contains(errb, "UPUBTWO") {
		t.Errorf("refusal + probes: exit %d\n%s", code, errb)
	}
	// a wrapped probes error alone on an applied run is the warning
	useEngine(t, &fakeEngine{st: appliedStatus(), err: fmt.Errorf("revoking: %w", pe)})
	_, errb, code = p.run("policy", "apply", "policy.json")
	if code != 0 || strings.Contains(errb, "apply failed") || !strings.Contains(errb, "UPUBTWO") {
		t.Errorf("wrapped: exit %d\n%s", code, errb)
	}
}

// With no policy in force no reissue or delete puts anything back, so a first apply names neither.
func TestFirstApplyOverLostRevocationsNamesNoWayOut(t *testing.T) {
	p := newPlanFixture(t)
	p.answering("nats1", "nats2")
	p.file("policy.json", planNewFile)
	f := &fakeEngine{err: fmt.Errorf("%w: user key UABCDEFG...", policyapply.ErrRevocationsLost)}
	useEngine(t, f)
	_, errb, code := p.run("policy", "apply", "policy.json")
	if code != 1 || f.calls != 1 || !strings.Contains(errb, "UABCDEFG") || strings.Contains(errb, "reissue") {
		t.Errorf("exit %d, calls %d\n%s", code, f.calls, errb)
	}
}

// While a generation is pending a reissue and a delete refuse too, so neither is named as the way out (#3041).
func TestLostRevocationsWhilePendingNameNoWayOut(t *testing.T) {
	lost := fmt.Errorf("%w: user key UABCDEFG...", policyapply.ErrRevocationsLost)
	for name, args := range map[string][]string{
		"finish":      {"policy", "apply", "--finish"},
		"with a file": {"policy", "apply", "policy.json"},
	} {
		t.Run(name, func(t *testing.T) {
			p := applyFixture(t)
			if name != "finish" {
				p = newPlanFixture(t)
				p.state(1, 2, "")
				p.answering("nats1", "nats2")
				p.file("policy.json", planCutFile)
			}
			f := &fakeEngine{err: lost}
			useEngine(t, f)
			_, errb, code := p.run(args...)
			if code != 1 || !strings.Contains(errb, "UABCDEFG") || strings.Contains(errb, "reissue") {
				t.Errorf("exit %d\n%s", code, errb)
			}
		})
	}
}

// Apply refuses a record that lost revocations and names the way out (#3029).
func TestApplyOverLostRevocationsNamesTheWayOut(t *testing.T) {
	p := applyFixture(t)
	useEngine(t, &fakeEngine{err: fmt.Errorf("%w: user key UABCDEFG...", policyapply.ErrRevocationsLost)})
	_, errb, code := p.run("policy", "apply", "policy.json")
	for _, want := range []string{"apply failed: ", "UABCDEFG", "a reissue or delete of any endpoint under the policy puts them back",
		"mashctl endpoint reissue ADDRESS", "then run again:", "mashctl policy apply "} {
		if !strings.Contains(strings.Join(strings.Fields(errb), " "), want) {
			t.Errorf("no %q in:\n%s", want, errb)
		}
	}
	if code != 1 {
		t.Errorf("exit %d", code)
	}
}

// The engine joins the probes error onto any apply error: the live credentials are named whatever the state.
func TestApplyProbesNotRevokedAnyState(t *testing.T) {
	pe := &engine.ProbesNotRevokedError{Credentials: []string{"UPUBONE", "UPUBTWO"}, Err: errors.New("timed out")}
	want := "could not revoke the probe credentials: timed out; still live: UPUBONE, UPUBTWO"
	refused := &engine.Refusals{List: []listset.Refusal{{Stage: "check", Entry: "e", Reason: "r"}}}
	cases := []struct {
		name    string
		st      policyapply.Status
		err     error
		outcome string
		stderr  string
	}{
		{"partial", partialStatus(), errors.Join(engine.ErrPending, pe), "partial", "reached 1 of 2 servers"},
		{"refusal", policyapply.Status{}, errors.Join(refused, pe), "refused", "[check] e: r"},
		{"moved", policyapply.Status{}, errors.Join(&policyapply.GenerationMovedError{InForce: 3}, pe), "conflict", "generation 3 was applied by another run"},
		{"failure", policyapply.Status{}, errors.Join(errors.New("boom"), pe), "", "apply failed: boom"},
		{"nested joins", policyapply.Status{}, errors.Join(errors.New("boom"), errors.Join(errors.New("bang"), pe)), "", "apply failed"},
		{"applied, wrapped probes, rest", appliedStatus(), errors.Join(errors.New("boom"), fmt.Errorf("x: %w", pe)), "", "apply failed: boom"},
		{"probes alone", policyapply.Status{}, pe, "", "apply failed: revoke the probes: timed out"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := applyFixture(t)
			useEngine(t, &fakeEngine{st: c.st, err: c.err})
			_, errb, code := p.run("policy", "apply", "policy.json")
			if code != 1 || !strings.Contains(errb, c.stderr) {
				t.Errorf("exit %d\n%s", code, errb)
			}
			if c.name != "probes alone" && !strings.Contains(strings.Join(strings.Fields(errb), " "), "warning: "+want) {
				t.Errorf("stderr lacks the warning:\n%s", errb)
			}
			if c.outcome == "" {
				return // the failure report is not the outcome JSON
			}
			useEngine(t, &fakeEngine{st: c.st, err: c.err})
			out, errb, code := p.run("--json", "policy", "apply", "policy.json")
			var m struct {
				Outcome  string   `json:"outcome"`
				Warnings []string `json:"warnings"`
			}
			if err := json.Unmarshal([]byte(out), &m); err != nil || code != 1 || m.Outcome != c.outcome {
				t.Fatalf("json: exit %d %v\n%s\n%s", code, err, out, errb)
			}
			found := false
			for _, w := range m.Warnings {
				found = found || w == want
			}
			if !found {
				t.Errorf("JSON warnings lack the credentials: %v", m.Warnings)
			}
		})
	}
}

func TestSplitProbesNotRevokedWrapped(t *testing.T) {
	pe := &engine.ProbesNotRevokedError{Credentials: []string{"K"}, Err: errors.New("x")}
	if p, rest, ok := splitProbesNotRevoked(fmt.Errorf("a: %w", fmt.Errorf("b: %w", pe))); !ok || p != pe || rest != nil {
		t.Errorf("single wrapped: %v %v %v", p, rest, ok)
	}
	other := errors.New("other")
	if p, rest, ok := splitProbesNotRevoked(errors.Join(other, fmt.Errorf("a: %w", pe))); !ok || p != pe || rest.Error() != "other" {
		t.Errorf("joined with wrapped: %v %v %v", p, rest, ok)
	}
	if _, rest, ok := splitProbesNotRevoked(fmt.Errorf("a: %w", other)); ok || rest == nil {
		t.Errorf("no probes error: %v %v", rest, ok)
	}
	// two joins deep, with other errors at both levels: both survive in rest
	other2 := errors.New("other2")
	p, rest, ok := splitProbesNotRevoked(errors.Join(other, errors.Join(other2, fmt.Errorf("a: %w", pe))))
	if !ok || p != pe || rest == nil || !errors.Is(rest, other) || !errors.Is(rest, other2) || errors.Is(rest, pe) {
		t.Errorf("nested joins: %v %v %v", p, rest, ok)
	}
	// two joins deep with nothing else
	if p, rest, ok := splitProbesNotRevoked(errors.Join(errors.Join(fmt.Errorf("a: %w", pe)))); !ok || p != pe || rest != nil {
		t.Errorf("nested joins alone: %v %v %v", p, rest, ok)
	}
}

func TestProbesWarningNotRecordedOnly(t *testing.T) {
	w := probesWarning(&engine.ProbesNotRevokedError{NotRecorded: []string{"UPUBONE"}, Err: errors.New("disk full")})
	if strings.Contains(w, "still live") || !strings.Contains(w, "revoked, but the issue record could not be updated: disk full") ||
		!strings.Contains(w, "not recorded: UPUBONE") {
		t.Errorf("warning = %q", w)
	}
}

// An unchanged file whose proof failed on some servers made no generation: the text says the proof failed, not that a
// generation is pending (#2333).
func TestApplyUnchangedProofFailedIsNotPending(t *testing.T) {
	var out, errb bytes.Buffer
	v := &applyView{file: "policy.json", clean: "policy.json", was: 2, unchanged: true, stdout: &out, stderr: &errb}
	// what the engine's re-proof returns: failures and a proof, no server list
	st := policyapply.Status{Generation: 2, State: policyapply.StatePartial,
		Failing: []policyapply.Failure{{Server: "tls://nats2:4222", Check: policyapply.CheckProof, Detail: "did not apply the record"}}}
	if code := v.partial(st); code != 1 {
		t.Fatalf("exit %d", code)
	}
	got := errb.String()
	for _, want := range []string{"error: generation 2 is in force, but 1 server did not prove it", "tls://nats2:4222  " + string(policyapply.CheckProof) + ": did not apply the record", "hint: prove it again: mashctl policy apply policy.json"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "pending") || strings.Contains(got, "finish") {
		t.Errorf("says pending or finish:\n%s", got)
	}
	// a changed file (a real pending generation) keeps its wording
	errb.Reset()
	v = &applyView{file: "policy.json", clean: "policy.json", was: 1, stdout: &out, stderr: &errb}
	v.partial(partialStatus())
	if !strings.Contains(errb.String(), "generation 2 reached 1 of 2 servers; it is pending") || !strings.Contains(errb.String(), "finish it") {
		t.Errorf("a real pending generation lost its wording:\n%s", errb.String())
	}
}

// The whole command, with the Status a re-proof of the generation in force really returns (no server list).
func TestApplyUnchangedReproofFailsEndToEnd(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planSameFile)
	st := policyapply.Status{Generation: 1, State: policyapply.StatePartial,
		Failing: []policyapply.Failure{{Server: "nats2", Check: policyapply.CheckProof, Detail: "did not apply the record"}}}
	useEngine(t, &fakeEngine{st: st, err: errors.New("generation 1 in force is not proved on every server")})
	_, errb, code := p.run("policy", "apply", "policy.json")
	if code != 1 || !strings.Contains(errb, "generation 1 is in force, but 1 server did not prove it") ||
		!strings.Contains(errb, "hint: prove it again: mashctl policy apply policy.json") || strings.Contains(errb, "pending") {
		t.Errorf("exit %d\n%s", code, errb)
	}
}

// longRefusals are the size and inbox refusals as the engine words them, with the longest texts they carry.
func longRefusals() []listset.Refusal {
	return []listset.Refusal{
		{Stage: listset.StageSize, Entry: `sender o.ops.alice, server "nats1"`, Reason: "its connect line would be 4300 bytes, over the 4096 byte limit (user JWT 3100 plus 1200 of options)"},
		{Stage: policydoc.StageInbox, Entry: "inbox", Reason: policyserve.NoInboxDetail([]string{"o.dev.carol", "o.dev.dave", "o.dev.erin", "o.dev.finn"})},
		{Stage: policydoc.StageInbox, Entry: "inbox", Reason: policyserve.SuspendedInboxDetail([]string{"o.dev.gina"})},
	}
}
