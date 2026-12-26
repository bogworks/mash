//go:build policy

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policycheck"
	"github.com/bogworks/mash/internal/policycutoff"
	"github.com/bogworks/mash/internal/sap"
)

// planFixture is a server with the five endpoints of the show tests in its directory, the system account answering
// for two servers, and the working directory the policy files are written in.
type planFixture struct {
	*showEnv
	dir string
}

func newPlanFixture(t *testing.T) *planFixture {
	t.Helper()
	s := newShowEnv(t, true)
	for _, a := range strings.Fields(showEndpoints) {
		addr, err := sap.ParseAddress(a)
		if err != nil {
			t.Fatal(err)
		}
		s.seed(addr)
	}
	dir := t.TempDir()
	t.Chdir(dir)
	return &planFixture{showEnv: s, dir: dir}
}

func (p *planFixture) file(name, body string) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, name), []byte(body), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// planFile is a policy file for owner o: ops mails and prompts dev, alice may not mail or prompt carol (the state
// the show tests write as generation 1).
const planSameFile = `{"schema":"mash.groups/1","owner":"o",
 "rules":[{"verbs":["mail","prompt"],"from":"ops","to":"dev"}],
 "exceptions":[{"from":"o.ops.alice","to":"o.dev.carol","effect":"deny"}]}`

// planNewFile: ops may only mail dev (a change), dev may mail ops (an add), and the exception is gone (a remove).
const planNewFile = `{"schema":"mash.groups/1","owner":"o",
 "rules":[{"verbs":["mail"],"from":"ops","to":"dev"},
          {"verbs":["mail"],"from":"dev","to":"ops"},
          {"verbs":["mail","prompt"],"from":"qa","to":"qa"}],
 "exceptions":[]}`

func TestPlanServersEmptyPolicy(t *testing.T) {
	p := newPlanFixture(t)
	p.state(0, 0, "")
	p.answering("nats1", "nats2")
	p.file("policy.json", planSameFile)
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	for _, want := range []string{
		"plan for owner o: nothing in force; this would be generation 1\n",
		"servers: " + p.e.URL + " (from MASH_SERVER)\n",
		"  add     rule ops -> dev (policy.json:2:11): mail, prompt\n",
		"  add     exception o.ops.alice -> o.dev.carol (policy.json:3:16)\n          denies mail, prompt\n",
		"reach lost:   o.ops.alice -> o.dev.carol, prompt\n",
		"size: ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "reach gained") || !strings.HasSuffix(out, "nothing was changed\n") {
		t.Errorf("stdout:\n%s", out)
	}
	if !strings.Contains(errb, "info: nothing in force: every pair is open today;") {
		t.Errorf("stderr %q", errb)
	}
	if !strings.Contains(errb, "warning: group qa is in no rule: 1 endpoint denied mail and prompt both ways\n") {
		t.Errorf("stderr %q", errb)
	}
	for _, l := range strings.Split(out, "\n")[1:] {
		if len(l) > 80 {
			t.Errorf("line over 80 columns: %q", l)
		}
	}
}

func TestPlanServersChanges(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planNewFile)
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	for _, want := range []string{
		"plan for owner o: generation 1 in force; this would be generation 2\n",
		"  change  rule ops -> dev (policy.json:2:11): now mail (was mail, prompt)\n",
		"  add     rule dev -> ops (policy.json:3:11): mail\n",
		"  add     rule qa -> qa (policy.json:4:11): mail, prompt\n",
		"  remove  exception o.ops.alice -> o.dev.carol\n          denies mail, prompt\n",
		"reach gained: dev -> ops, mail (4 pairs)\n",
		"reach gained: o.ops.alice -> o.dev.carol, mail\n",
		"reach lost:   ops -> dev, prompt (3 of 4 pairs)\n",
		"reconnects: ",
		"plan: 2 to add, 1 to change, 1 to remove; ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if !strings.HasSuffix(out, "nothing was changed\n") {
		t.Errorf("last line:\n%s", out)
	}
	// plain plan has no in-flight line; --detail adds it and names the endpoints
	if strings.Contains(out, "delivery unknown") {
		t.Errorf("plain plan has the in-flight line:\n%s", out)
	}
	dout, _, code := p.run("policy", "plan", "policy.json", "--detail")
	if code != 0 || !strings.Contains(dout, "delivery unknown") || !strings.Contains(dout, "  ops: o.ops.alice, o.ops.dave\n") {
		t.Errorf("--detail exit %d:\n%s", code, dout)
	}
}

func TestPlanServersNothingDifferent(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planSameFile)
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	if !strings.Contains(out, "plan: nothing differs; generation 1 in force matches policy.json\n") || !strings.HasSuffix(out, "nothing was changed\n") ||
		strings.Contains(out, "reach ") || strings.Contains(out, "  add ") {
		t.Errorf("stdout:\n%s", out)
	}
	jout, _, code := p.run("policy", "plan", "policy.json", "--json")
	var m struct {
		Different bool `json:"different"`
	}
	if code != 0 || json.Unmarshal([]byte(jout), &m) != nil || m.Different {
		t.Errorf("--json exit %d: %s", code, jout)
	}
}

func TestPlanServersFlagServer(t *testing.T) {
	p := newPlanFixture(t)
	p.state(0, 0, "")
	p.answering("nats1")
	p.file("policy.json", planSameFile)
	delete(p.env, "MASH_SERVER")
	out, errb, code := p.run("--server", p.e.URL, "policy", "plan", "policy.json")
	if code != 0 || !strings.Contains(out, "servers: "+p.e.URL+" (from --server)\n") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	// --offline asks no server
	_, errb, code = p.run("--server", p.e.URL, "policy", "plan", "policy.json", "--offline")
	if code != 2 || !strings.Contains(errb, "plan --offline asks no server") {
		t.Errorf("offline with --server: exit %d %q", code, errb)
	}
}

func TestPlanServersUnreachable(t *testing.T) {
	p := newPlanFixture(t)
	p.file("policy.json", planSameFile)
	p.env["MASH_SERVER"] = "nats://127.0.0.1:1"
	out, errb, code := p.run("policy", "plan", "policy.json")
	want := "error: no server reachable for o: tried nats://127.0.0.1:1\n" +
		"  servers from MASH_SERVER\n" +
		"hint: to see what it compiles to: mashctl policy plan policy.json --offline\n"
	if code != 1 || out != "" || errb != want {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	// the system account cannot be asked: the plan is made from the ledger, and says so
	p = newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
	notAsked(t)
	p.file("policy.json", planSameFile)
	out, errb, code = p.run("policy", "plan", "policy.json")
	if code != 0 || !strings.Contains(out, "nothing differs") || !strings.Contains(errb, "warning: the servers were not asked") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	// a server that does not apply the generation in force is named
	p = newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answeringAt(map[string]*uint64{"nats2": gp(0)}, "nats1")
	p.file("policy.json", planSameFile)
	_, errb, code = p.run("policy", "plan", "policy.json")
	if code != 0 || !strings.Contains(errb, "warning: generation 1 is not in force on every server") || !strings.Contains(errb, "nats2  unreachable (last seen at generation 1)") {
		t.Errorf("exit %d\n%s", code, errb)
	}
}

func TestPlanServersJSONShape(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planNewFile)
	out, errb, code := p.run("policy", "plan", "policy.json", "--json")
	if code != 0 || errb != "" {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not JSON: %v: %q", err, out)
	}
	if m["valid"] != true || m["offline"] != false || m["compared_with_servers"] != false && m["compared_with_servers"] != true ||
		m["compared_with_servers"] != true || m["changed"] != false || m["different"] != true ||
		m["generation_in_force"] != float64(1) || m["generation_next"] != float64(2) || m["owner"] != "o" {
		t.Errorf("flags: %v", m)
	}
	for _, k := range []string{"servers", "changes", "reach_gained", "reach_lost", "cutoffs", "reconnects", "warnings"} {
		if _, ok := m[k].([]any); !ok {
			t.Errorf("%s is %v, want an array", k, m[k])
		}
	}
	size, _ := m["size"].(map[string]any)
	if size["limit_bytes"] != float64(1<<20) || size["bytes"].(float64) <= 0 || size["room_endpoints"].(float64) <= 0 {
		t.Errorf("size: %v", m["size"])
	}
	sum, _ := m["summary"].(map[string]any)
	if sum["add"] != float64(2) || sum["change"] != float64(1) || sum["remove"] != float64(1) {
		t.Errorf("summary: %v", m["summary"])
	}
	// nothing in force, nothing different: still arrays, never null
	p.state(0, 0, "")
	p.file("empty.json", `{"schema":"mash.groups/1","owner":"o","rules":[],"exceptions":[]}`)
	out, _, code = p.run("policy", "plan", "empty.json", "--json")
	if code != 0 || strings.Contains(out, "null") {
		t.Errorf("exit %d: %q", code, out)
	}
}

func TestPlanServersSizeLine(t *testing.T) {
	p := newPlanFixture(t)
	p.state(0, 0, "")
	p.answering("nats1")
	p.file("policy.json", planSameFile)
	out, _, code := p.run("policy", "plan", "policy.json")
	var size string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "size: ") {
			size = l
		}
	}
	if code != 0 || !strings.Contains(size, " KiB of 1,024 KiB; room for about ") || !strings.HasSuffix(size, " more endpoints") {
		t.Errorf("exit %d, size line %q", code, size)
	}
}

func TestPlanRefusedExitsOne(t *testing.T) {
	plan := listset.Plan{Refused: true, Refusals: []listset.Refusal{{Stage: listset.StageCheck, Entry: "rule 1", Reason: "it reaches nobody"}}}
	var out, errb bytes.Buffer
	code := planRefused("policy.json", "o", plan, nil, 0, 0, false, &out, &errb, nil, nil)
	if code != 1 || out.Len() != 0 || !strings.HasPrefix(errb.String(), "  [check] rule 1: it reaches nobody\nerror: policy.json is refused; nothing was changed\n") {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := planRefused("policy.json", "o", plan, nil, 0, 0, true, &out, &errb, nil, nil); code != 1 || !strings.Contains(out.String(), `"refused":true`) {
		t.Errorf("--json exit %d: %s", code, out.String())
	}
}

// A refusal on size or inbox keeps to 80 columns: the long reasons wrap under their [stage] line, and the hint puts its
// command on its own line (standing order 18).
func TestPlanRefusedLinesFitEightyColumns(t *testing.T) {
	plan := listset.Plan{Refused: true, Refusals: longRefusals()}
	var out, errb bytes.Buffer
	if code := planRefused("policy.json", "o", plan, nil, 0, 0, false, &out, &errb, nil, nil); code != 1 || out.Len() != 0 {
		t.Fatalf("exit %d\nstdout %q\nstderr %q", code, out.String(), errb.String())
	}
	for _, want := range []string{"  [size] sender o.ops.alice,", "  [inbox] inbox: o.dev.carol, o.dev.dave, o.dev.erin and 1 more: no inbox yet.", "error: policy.json is refused; nothing was changed\n",
		"hint: remove exceptions, or delete endpoints you no longer use:\n  mashctl endpoint delete NAME\n"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errb.String())
		}
	}
	for _, l := range strings.Split(errb.String(), "\n") {
		if strings.HasPrefix(l, "  mashctl ") {
			continue // the command to paste stays on one line
		}
		if len([]rune(l)) > 80 {
			t.Errorf("%d columns: %q", len([]rune(l)), l)
		}
	}
}

func TestPlanCutoffHints(t *testing.T) {
	addr := func(s string) sap.Address {
		a, err := sap.ParseAddress(s)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	bob, alice, carol := addr("o.dev.bob"), addr("o.ops.alice"), addr("o.dev.carol")
	cuts := []policycutoff.Cut{{From: bob, To: alice, Count: 9, Reason: "no rule lets dev mail ops"}}
	got := strings.Join(cutoffHints("policy.json", cuts, listset.ListSet{Owner: "o"}, nil), "\n")
	want := `hint: to keep that mail, add this to "exceptions" in policy.json:
  { "from": "o.dev.bob", "to": "o.ops.alice", "effect": "allow" }
hint: to cut it off anyway, run:
  mashctl policy apply policy.json --block-recent-senders`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	// a deny rule defeats an allow exception, so none is offered
	denied := listset.ListSet{Owner: "o", Rules: []listset.GroupRule{{From: "o.dev", To: "o.ops", Verbs: []listset.Verb{listset.Mail}, Effect: listset.Deny}}}
	got = unwrapHints(cutoffHints("policy.json", []policycutoff.Cut{{From: bob, To: alice, Count: 1}, {From: carol, To: alice, Count: 2}}, denied, nil))
	if strings.Contains(got, `"effect": "allow"`) || !strings.Contains(got, "a deny in policy.json stops o.dev.bob -> o.ops.alice, o.dev.carol -> o.ops.alice") {
		t.Errorf("got:\n%s", got)
	}
}

// withLimits makes the servers report these size limits, on top of what answering set up.
func (p *planFixture) withLimits(l ...listset.ServerLimits) {
	p.t.Helper()
	prev := policyServersAnswering
	p.t.Cleanup(func() { policyServersAnswering = prev })
	policyServersAnswering = func(ctx context.Context, cfg config.Config, env func(string) string, account string) (policyServerRecords, error) {
		r, err := prev(ctx, cfg, env, account)
		r.Limits = l
		return r, err
	}
}

// With nothing in force every pair is open, so a first policy only loses reach, and every endpoint reconnects.
func TestPlanServersFirstPolicyLosesReach(t *testing.T) {
	p := newPlanFixture(t)
	p.state(0, 0, "")
	p.answering("nats1", "nats2")
	p.file("policy.json", planSameFile)
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	if strings.Contains(out, "reach gained") {
		t.Errorf("a first policy gains no reach:\n%s", out)
	}
	for _, want := range []string{
		"reach lost:   o.ops.alice -> o.dev.carol, mail\n",
		"reach lost:   o.ops.alice -> o.dev.carol, prompt\n",
		"reach lost:   dev -> ops, mail (4 pairs)\n",
		"reach lost:   qa -> ops, mail (2 pairs)\n",
		"reach lost:   ops -> qa, mail (2 pairs)\n",
		"reconnects: 5 endpoints get new rules (dev: 2, ops: 2, qa: 1)\n",
		"0 pairs gain reach, ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	jout, _, code := p.run("policy", "plan", "policy.json", "--json")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, jout)
	}
	var m struct {
		Gained     []planReach     `json:"reach_gained"`
		Lost       []planReach     `json:"reach_lost"`
		Reconnects []planReconnect `json:"reconnects"`
		Summary    planSummary     `json:"summary"`
	}
	if err := json.Unmarshal([]byte(jout), &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Gained) != 0 || len(m.Lost) == 0 || len(m.Reconnects) != 3 || m.Summary.Reconnects != 5 || m.Summary.PairsGain != 0 || m.Summary.PairsLose == 0 {
		t.Errorf("json: %+v", m)
	}
}

// The size check runs against the limits the servers report, not the nats-server defaults: a server whose connect
// line is smaller than the defaults refuses a file the defaults accept, a larger one accepts it, and with the servers
// not asked the defaults apply and the plan says so. (The test server cannot hold enough endpoints to push a file
// past the 4096-byte default, so the refusing limit is the smaller one.)
func TestPlanServersUsesServerLimits(t *testing.T) {
	p := newPlanFixture(t)
	p.state(0, 0, "")
	p.answering("nats1")
	p.file("policy.json", planSameFile)
	p.withLimits(listset.ServerLimits{Server: "nats1", MaxConnectLine: 300, MaxAccountJWT: 1 << 20})
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 1 || !strings.Contains(errb, "connect line") || !strings.Contains(errb, "byte limit (user JWT") {
		t.Fatalf("a 300-byte connect line should refuse: exit %d\n%s\n%s", code, out, errb)
	}
	p.withLimits(listset.ServerLimits{Server: "nats1", MaxConnectLine: 1 << 20, MaxAccountJWT: 1 << 20})
	out, errb, code = p.run("policy", "plan", "policy.json")
	if code != 0 || strings.Contains(errb, "connect line") || strings.Contains(errb, "nats-server defaults") {
		t.Fatalf("larger limits should fit: exit %d\n%s\n%s", code, out, errb)
	}
	// a smaller account limit shows in the size line
	p.withLimits(listset.ServerLimits{Server: "nats1", MaxConnectLine: 1 << 20, MaxAccountJWT: 512 << 10})
	out, _, code = p.run("policy", "plan", "policy.json")
	if code != 0 || !strings.Contains(out, " of 512 KiB") {
		t.Errorf("exit %d\n%s", code, out)
	}
	// servers that answered without limits, and servers not asked: defaults, said so
	p.withLimits()
	_, errb, code = p.run("policy", "plan", "policy.json")
	if code != 0 || !strings.Contains(errb, "warning: the servers reported no limits\n  the size check uses the nats-server defaults, not your servers' limits:\n") {
		t.Errorf("exit %d\n%s", code, errb)
	}
	notAsked(t)
	_, errb, code = p.run("policy", "plan", "policy.json")
	if code != 0 || !strings.Contains(errb, "warning: the servers were not asked for their limits\n  the size check uses the nats-server defaults, not your servers' limits:\n") {
		t.Errorf("exit %d\n%s", code, errb)
	}
}

// Limits from a server set that is not complete still size-check the plan, with a warning that a silent server may differ.
func TestPlanServersIncompleteSetWarnsOnLimits(t *testing.T) {
	const warn = "not every server answered"
	limits := listset.ServerLimits{Server: "nats1", MaxConnectLine: 1 << 20, MaxAccountJWT: 512 << 10}
	run := func(complete bool) (string, string, string) {
		p := newPlanFixture(t)
		p.state(0, 0, "")
		p.answering("nats1")
		p.file("policy.json", planSameFile)
		p.withLimits(limits)
		prev := policyServersAnswering
		p.t.Cleanup(func() { policyServersAnswering = prev })
		policyServersAnswering = func(ctx context.Context, cfg config.Config, env func(string) string, account string) (policyServerRecords, error) {
			r, err := prev(ctx, cfg, env, account)
			r.Complete = complete
			return r, err
		}
		out, errb, code := p.run("policy", "plan", "policy.json")
		if code != 0 {
			t.Fatalf("complete=%v: exit %d\n%s\n%s", complete, code, out, errb)
		}
		jout, _, code := p.run("policy", "plan", "policy.json", "--json")
		if code != 0 {
			t.Fatalf("complete=%v --json: exit %d\n%s", complete, code, jout)
		}
		return out, errb, jout
	}
	out, errb, jout := run(false)
	if !strings.Contains(out, " of 512 KiB") || !strings.Contains(errb, warn) {
		t.Errorf("incomplete: the plan should print with the warning\n%s\n%s", out, errb)
	}
	var m struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(jout), &m); err != nil || !strings.Contains(strings.Join(m.Warnings, "\n"), warn) {
		t.Errorf("incomplete: JSON warnings %v (%v)", m.Warnings, err)
	}
	out, errb, jout = run(true)
	if !strings.Contains(out, " of 512 KiB") || strings.Contains(errb, warn) || strings.Contains(jout, warn) {
		t.Errorf("complete: no warning expected\n%s\n%s\n%s", out, errb, jout)
	}
}

// A changed file over a server limit with no revocation in force is refused by the size check alone: each [size]
// line prints once, not once by the dry run and again by the plan.
func TestPlanServersSizeRefusalPrintsOnce(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planChangedFile)
	// a connect line far under what an endpoint needs, and an account JWT far under the estimate
	p.withLimits(
		listset.ServerLimits{Server: "nats1", MaxConnectLine: 300, MaxAccountJWT: 1 << 20},
		listset.ServerLimits{Server: "nats2", MaxConnectLine: 1 << 20, MaxAccountJWT: 100})
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 1 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	seen := map[string]int{}
	size := 0
	// a wrapped line goes on with four more spaces: join it to its first line, then count whole refusals
	var logical []string
	for _, l := range strings.Split(errb, "\n") {
		switch {
		case l == "":
		case strings.HasPrefix(l, "    ") && !strings.HasPrefix(l, "  [") && len(logical) > 0:
			logical[len(logical)-1] += " " + strings.TrimSpace(l)
		default:
			logical = append(logical, l)
		}
	}
	for _, l := range logical {
		seen[l]++
		if strings.Contains(l, "[size]") {
			size++
		}
	}
	if size < 1 {
		t.Errorf("want a [size] refusal, got none:\n%s", errb)
	}
	for l, n := range seen {
		if n != 1 {
			t.Errorf("line printed %d times: %q\n%s", n, l, errb)
		}
	}
	t.Logf("stderr:\n%s", errb)
}

// The inbox check of apply runs in plan: a changed file that adds an address (one the policy in force has not seen)
// whose inbox is missing or suspended is refused, exit 1.
func TestPlanServersInboxRefusal(t *testing.T) {
	const newcomer = "o.qa.frank"
	for _, c := range []struct {
		name  string
		setup func(p *planFixture, a sap.Address)
		want  string
	}{
		{"missing", func(p *planFixture, a sap.Address) {
			js, err := jetstream.New(p.e.Conn(p.t, p.e.AdminCreds))
			if err != nil {
				p.t.Fatal(err)
			}
			if err := js.DeleteStream(context.Background(), a.InboxStream()); err != nil {
				p.t.Fatal(err)
			}
		}, "no inbox yet"},
		{"suspended", func(p *planFixture, a sap.Address) {
			if _, err := p.adminOf().Suspend(context.Background(), a); err != nil {
				p.t.Fatal(err)
			}
		}, "its inbox is suspended"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPlanFixture(t)
			// the policy in force was lowered before the newcomer existed
			var before []string
			for _, a := range strings.Fields(showEndpoints) {
				if a != newcomer {
					before = append(before, a)
				}
			}
			p.stateOf(showGroupFile(), before, 1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
			p.answering("nats1")
			a, err := sap.ParseAddress(newcomer)
			if err != nil {
				t.Fatal(err)
			}
			c.setup(p, a)
			p.file("policy.json", planChangedFile)
			out, errb, code := p.run("policy", "plan", "policy.json")
			t.Logf("exit %d\nstdout:\n%s\nstderr:\n%s", code, out, errb)
			flat := strings.Join(strings.Fields(errb), " ")
			if strings.Contains(errb, "delete endpoints you no longer use") {
				t.Errorf("an inbox refusal carries the size stop's hint:\n%s", errb)
			}
			for _, l := range strings.Split(errb, "\n") {
				if len(l) > 80 {
					t.Errorf("%d columns: %q", len(l), l)
				}
			}
			if code != 1 || !strings.Contains(errb, "[inbox]") || !strings.Contains(errb, newcomer) || !strings.Contains(flat, c.want) {
				t.Errorf("want exit 1 and an [inbox] refusal naming %s (%q): exit %d\n%s\n%s", newcomer, c.want, code, out, errb)
			}
		})
	}
}

// planChangedFile is planSameFile with one verb fewer on the rule: a change, and no larger.
const planChangedFile = `{"schema":"mash.groups/1","owner":"o",
 "rules":[{"verbs":["mail"],"from":"ops","to":"dev"}],
 "exceptions":[{"from":"o.ops.alice","to":"o.dev.carol","effect":"deny"}]}`

// Apply counts the revocations the account JWT carries now in its size check; the plan does too. A changed file that
// fits the account limit with none can be refused with many, and then plan exits 1 as apply would refuse it.
func TestPlanServersCountsRevocations(t *testing.T) {
	const revs = 300
	var gf listset.GroupFile
	if err := json.Unmarshal([]byte(planChangedFile), &gf); err != nil {
		t.Fatal(err)
	}
	ls, err := listset.Lower(gf, strings.Fields(showEndpoints))
	if err != nil {
		t.Fatal(err)
	}
	changed, err := listset.Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	zero, err := listset.MeasureEndpoints(changed, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	many, err := listset.MeasureEndpoints(changed, revs, 0)
	if err != nil {
		t.Fatal(err)
	}
	limit := (zero.AccountBytes + many.AccountBytes) / 2
	var held func(p *planFixture) string // the record nats1 applies; nil: the committed one
	run := func(file string, n int) (string, string, int) {
		p := newPlanFixture(t)
		p.inForceRevs = n
		p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
		p.answering("nats1")
		if held != nil {
			tok := held(p)
			p.showSetServerJWTs(map[string]string{"nats1": tok, "nats2": tok})
		}
		p.file("policy.json", file)
		p.withLimits(listset.ServerLimits{Server: "nats1", MaxConnectLine: 1 << 20, MaxAccountJWT: limit})
		return p.run("policy", "plan", "policy.json")
	}
	if out, errb, code := run(planChangedFile, 0); code != 0 {
		t.Fatalf("no revocations should fit: exit %d\n%s\n%s", code, out, errb)
	}
	out, errb, code := run(planChangedFile, revs)
	if code != 1 || strings.Count(errb, "[size]") != 1 {
		t.Fatalf("%d revocations should refuse: exit %d\n%s\n%s", revs, code, out, errb)
	}
	// The same file as in force is not a change: apply writes no JWT, so plan does not refuse it either.
	out, errb, code = run(planSameFile, revs)
	if code != 0 || strings.Contains(errb, "[size]") {
		t.Fatalf("an identical file should not be refused: exit %d\n%s\n%s", code, out, errb)
	}
	// Another tenant changed the revocations on the servers since the commit: apply builds on those, so they count.
	held = func(p *planFixture) string {
		return showResigned(t, p.jwtFor(1), func(c *jwt.AccountClaims) { c.Revocations = nil })
	}
	if out, errb, code := run(planChangedFile, revs); code != 0 {
		t.Fatalf("no revocations on the servers should fit: exit %d\n%s\n%s", code, out, errb)
	}
	held = func(p *planFixture) string {
		return showResigned(t, p.jwtFor(1), func(c *jwt.AccountClaims) {
			for range revs {
				showRevoke(c)
			}
		})
	}
	if out, errb, code := run(planChangedFile, 0); code != 1 || strings.Count(errb, "[size]") != 1 {
		t.Fatalf("%d revocations on the servers should refuse: exit %d\n%s\n%s", revs, code, out, errb)
	}
}

// The record whose revocations count is the one apply builds on: the servers' own where they agree, the pending one
// after a partial apply, and the committed one where the servers were not asked or do not agree.
func TestPlanBaseRecord(t *testing.T) {
	all := func(toks ...string) *policyServerRecords {
		r := &policyServerRecords{Complete: true}
		for _, tok := range toks {
			r.Servers = append(r.Servers, policyServer{JWT: tok})
		}
		return r
	}
	unloaded := all("held", "")
	unloaded.Servers[1].NotLoaded = true
	silent := all("held", "held")
	silent.Complete = false
	jwts := appliedJWTs{InForce: "in force", Pending: "pending"}
	for name, c := range map[string]struct {
		probed *policyServerRecords
		jwts   appliedJWTs
		want   string
	}{
		"not asked":              {nil, jwts, "in force"},
		"agreed":                 {all("held", "held"), jwts, "held"},
		"one has not loaded it":  {unloaded, jwts, "held"},
		"one gave no record":     {all("held", ""), jwts, "in force"},
		"none has loaded it":     {all("", ""), jwts, "in force"},
		"a server is missing":    {silent, jwts, "in force"},
		"partial apply":          {all("in force", "pending"), jwts, "pending"},
		"a third record":         {all("in force", "pending", "other"), jwts, "in force"},
		"differ, none pending":   {all("in force", "other"), appliedJWTs{InForce: "in force"}, "in force"},
		"differ, not in pending": {all("in force", "other"), jwts, "in force"},
	} {
		if got := planBaseRecord(c.probed, c.jwts); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestAccountLimit(t *testing.T) {
	for _, c := range []struct {
		in   []listset.ServerLimits
		want int
	}{
		{nil, 0},
		{[]listset.ServerLimits{{MaxAccountJWT: 512 << 10}, {MaxAccountJWT: 64 << 10}}, 64 << 10},
		{[]listset.ServerLimits{{MaxAccountJWT: 8 << 20}}, listset.DefaultMaxAccountJWT},
		{[]listset.ServerLimits{{}}, listset.DefaultMaxAccountJWT},
	} {
		if got := accountLimit(c.in); got != c.want {
			t.Errorf("accountLimit(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

// A pair an earlier apply already denied loses nothing more: only a pair with mail reach in force is a cut.
func TestCutsFromInForce(t *testing.T) {
	addr := func(s string) sap.Address {
		a, err := sap.ParseAddress(s)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	bob, alice := addr("o.dev.bob"), addr("o.ops.alice")
	cuts := []policycutoff.Cut{{From: bob, To: alice, Count: 3}}
	lower := func(rules ...listset.FileRule) listset.ListSet {
		ls, err := listset.Lower(listset.GroupFile{Schema: listset.GroupsSchema, Owner: "o", Rules: rules}, strings.Fields(showEndpoints))
		if err != nil {
			t.Fatal(err)
		}
		return ls
	}
	// dev -> ops mail: allowed by a rule in one, by no rule (so denied) in the other
	allow := lower(listset.FileRule{Verbs: []listset.Verb{listset.Mail}, From: "dev", To: "ops"})
	deny := lower(listset.FileRule{Verbs: []listset.Verb{listset.Mail}, From: "ops", To: "dev"})

	if got, err := cutsFromInForce(cuts, &deny); err != nil || len(got) != 0 {
		t.Errorf("denied in force: %v, %v", got, err)
	}
	if got, err := cutsFromInForce(cuts, &allow); err != nil || len(got) != 1 {
		t.Errorf("allowed in force: %v, %v", got, err)
	}
	if got, err := cutsFromInForce(cuts, nil); err != nil || len(got) != 1 {
		t.Errorf("nothing in force: %v, %v", got, err)
	}
	other := listset.ListSet{Owner: "o"}
	if got, err := cutsFromInForce(cuts, &other); err != nil || len(got) != 1 {
		t.Errorf("sender not in the policy in force is open: %v, %v", got, err)
	}
}

// The pending record is hashed with the generation in force as its base: the same file at generation 1 matches, and
// the file given is not changed.
func TestPendingDigestUsesInForceBase(t *testing.T) {
	a := listset.ListSet{Owner: "o", Senders: []listset.SenderLists{{Sender: "o.dev.bob", Deny: []string{"o.ops.alice"}}}}
	b := listset.ListSet{Owner: "o", Senders: []listset.SenderLists{{Sender: "o.dev.bob", Deny: []string{"o.ops.carol"}}}}
	rec := a
	rec.Base = 1
	if got := pendingDigest(a, 1); got != listset.DigestListSet(rec) {
		t.Errorf("same file at generation 1 differs from its record digest")
	}
	if a.Base != 0 {
		t.Errorf("pendingDigest changed its argument: base %d", a.Base)
	}
	if pendingDigest(b, 1) == listset.DigestListSet(rec) {
		t.Errorf("a different file matched")
	}
}

// A generation pending from the same file at generation 1 is the same file (finish it); another file is not.
func TestPlanServersPendingSameFile(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 2, "")
	p.answering("nats1", "nats2")
	ls, err := listset.Lower(showGroupFile(), strings.Fields(showEndpoints))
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
	p.file("same.json", planSameFile)
	p.file("other.json", planNewFile)
	out, errb, _ := p.run("policy", "plan", "same.json")
	if strings.Contains(out+errb, "pending from another file") {
		t.Errorf("the same file is reported as another:\n%s\n%s", out, errb)
	}
	out, errb, _ = p.run("policy", "plan", "other.json")
	if !strings.Contains(out+errb, "generation 2 is pending from another file") {
		t.Errorf("another file not reported:\n%s\n%s", out, errb)
	}
}

// planNotedFile has a note on the rule that changes, so the plan line and the JSON carry it.
const planNotedFile = `{"schema":"mash.groups/1","owner":"o",
 "rules":[
  {"verbs":["mail"],"from":"ops","to":"dev","note":"ops mails, never prompts, dev"},
  {"verbs":["mail"],"from":"dev","to":"ops"}
 ],
 "exceptions":[
  {"from":"o.ops.alice","to":"o.dev.carol","effect":"allow","note":"carol takes alice's mail"}
 ]}`

func TestPlanServersPositionsInText(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planNotedFile)
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	for _, want := range []string{
		"  change  rule ops -> dev (policy.json:3:3): now mail (was mail, prompt)\n          note: \"ops mails, never prompts, dev\"\n",
		"  add     rule dev -> ops (policy.json:4:3): mail\n",
		"  add     exception o.ops.alice -> o.dev.carol (policy.json:7:3)\n          mail, prompt\n          note: \"carol takes alice's mail\"\n",
		// the exception in force is gone from the file: no position
		"  remove  exception o.ops.alice -> o.dev.carol\n          denies mail, prompt\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, l := range strings.Split(out, "\n") {
		if len(l) > 80 {
			t.Errorf("line over 80 columns: %q", l)
		}
	}
}

func TestPlanServersPositionsInJSON(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planNotedFile)
	out, errb, code := p.run("policy", "plan", "policy.json", "--json")
	if code != 0 || errb != "" {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	var m struct {
		Changes []map[string]any `json:"changes"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]any{}
	for _, c := range m.Changes {
		got[c["action"].(string)+" "+c["kind"].(string)+" "+c["from"].(string)] = c
	}
	chg := got["change rule ops"]
	if chg["line"] != float64(3) || chg["col"] != float64(3) || chg["note"] != "ops mails, never prompts, dev" {
		t.Errorf("change: %v", chg)
	}
	add := got["add rule dev"]
	if add["line"] != float64(4) || add["col"] != float64(3) {
		t.Errorf("add: %v", add)
	}
	if _, has := add["note"]; has {
		t.Errorf("add without a note has one: %v", add)
	}
	exc := got["add exception o.ops.alice"]
	if exc["line"] != float64(7) || exc["note"] != "carol takes alice's mail" {
		t.Errorf("exception: %v", exc)
	}
	rm := got["remove exception o.ops.alice"]
	if rm == nil {
		t.Fatalf("no remove in %v", m.Changes)
	}
	for _, k := range []string{"line", "col", "note"} {
		if _, has := rm[k]; has {
			t.Errorf("remove has %s: %v", k, rm)
		}
	}
}

func TestPlanCutoffHintsNamePosition(t *testing.T) {
	addr := func(s string) sap.Address {
		a, err := sap.ParseAddress(s)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	bob, alice, carol := addr("o.dev.bob"), addr("o.ops.alice"), addr("o.dev.carol")
	low := &policycheck.Lowering{
		File: listset.GroupFile{Owner: "o",
			Rules: []listset.FileRule{
				{Verbs: []listset.Verb{listset.Mail}, From: "dev", To: "ops"},
				{Verbs: []listset.Verb{listset.Mail, listset.Prompt}, From: "dev", To: "ops", Effect: listset.Deny},
			},
			Exceptions: []listset.FileException{{From: "o.dev.carol", To: "o.ops.alice", Effect: listset.ExceptionDeny}}},
		Rules:      []policycheck.EntryPos{{Line: 4, Col: 5}, {Line: 5, Col: 5, Note: "dev must not reach ops"}},
		Exceptions: []policycheck.EntryPos{{Line: 9, Col: 5}},
	}
	denied := listset.ListSet{Owner: "o", Rules: []listset.GroupRule{{From: "o.dev", To: "o.ops", Verbs: []listset.Verb{listset.Mail}, Effect: listset.Deny}}}
	got := unwrapHints(cutoffHints("policy.json", []policycutoff.Cut{{From: bob, To: alice, Count: 1}}, denied, newEntryLocator(low)))
	want := "hint: the deny rule at policy.json:5:5 (dev must not reach ops) stops o.dev.bob -> o.ops.alice; " +
		"an allow exception would not help, remove that deny to keep the mail"
	if !strings.Contains(got, want) || strings.Contains(got, `"effect": "allow"`) {
		t.Errorf("got:\n%s", got)
	}
	// a deny exception is named as one, with its rule: both go to keep the mail
	ls := listset.ListSet{Owner: "o", Senders: []listset.SenderLists{{Sender: "o.dev.carol", Deny: []string{"o.ops.alice"}}}}
	got = unwrapHints(cutoffHints("policy.json", []policycutoff.Cut{{From: carol, To: alice, Count: 1}}, ls, newEntryLocator(low)))
	if !strings.Contains(got, "hint: the deny rule at policy.json:5:5 (dev must not reach ops) and the deny exception at policy.json:9:5 stop o.dev.carol -> o.ops.alice; an allow") {
		t.Errorf("got:\n%s", got)
	}
}

// unwrapHints joins hint lines, putting each wrapped line back together.
func unwrapHints(lines []string) string {
	return strings.ReplaceAll(strings.Join(lines, "\n"), "\n    ", " ")
}

func mustAddr(t *testing.T, s string) sap.Address {
	t.Helper()
	a, err := sap.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// Every deny entry that covers a pair is named, so that removing them keeps the mail; pairs with the same entries
// share a hint; the hint wraps to the terminal width.
func TestPlanCutoffHintsNameEveryDeny(t *testing.T) {
	bob, alice := mustAddr(t, "o.dev.bob"), mustAddr(t, "o.ops.alice")
	mail := []listset.Verb{listset.Mail}
	low := &policycheck.Lowering{
		File: listset.GroupFile{Owner: "o",
			Rules: []listset.FileRule{
				{Verbs: mail, From: "*", To: "*", Effect: listset.Deny},
				{Verbs: mail, From: "dev", To: "ops", Effect: listset.Deny},
			},
			Exceptions: []listset.FileException{{From: "o.dev.bob", To: "o.ops.alice", Effect: listset.ExceptionDeny}}},
		Rules:      []policycheck.EntryPos{{Line: 5, Col: 5, Note: "lock everything"}, {Line: 6, Col: 5}},
		Exceptions: []policycheck.EntryPos{{Line: 12, Col: 5}},
	}
	denied := listset.ListSet{Owner: "o",
		Rules:   []listset.GroupRule{{From: "o.dev", To: "o.ops", Verbs: mail, Effect: listset.Deny}},
		Senders: []listset.SenderLists{{Sender: "o.dev.bob", Deny: []string{"o.ops.alice"}}}}
	got := unwrapHints(cutoffHints("policy.json", []policycutoff.Cut{{From: bob, To: alice, Count: 1}}, denied, newEntryLocator(low)))
	want := "hint: the deny rule at policy.json:5:5 (lock everything), the deny rule at policy.json:6:5 and the deny exception at policy.json:12:5 " +
		"stop o.dev.bob -> o.ops.alice; an allow exception would not help, remove those denies to keep the mail"
	if !strings.Contains(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	// a rule and an exception
	low.File.Rules = low.File.Rules[:1]
	low.Rules = low.Rules[:1]
	got = unwrapHints(cutoffHints("policy.json", []policycutoff.Cut{{From: bob, To: alice, Count: 1}}, denied, newEntryLocator(low)))
	want = "hint: the deny rule at policy.json:5:5 (lock everything) and the deny exception at policy.json:12:5 stop o.dev.bob -> o.ops.alice; " +
		"an allow exception would not help, remove those denies to keep the mail"
	if !strings.Contains(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	// two rules, no exception; one pair is covered by the rule alone and gets its own hint
	low.File.Exceptions, low.Exceptions = nil, nil
	low.File.Rules = append(low.File.Rules, listset.FileRule{Verbs: mail, From: "dev", To: "ops", Effect: listset.Deny})
	low.Rules = append(low.Rules, policycheck.EntryPos{Line: 6, Col: 5})
	got = unwrapHints(cutoffHints("policy.json", []policycutoff.Cut{{From: bob, To: alice, Count: 1}}, denied, newEntryLocator(low)))
	if !strings.Contains(got, "the deny rule at policy.json:5:5 (lock everything) and the deny rule at policy.json:6:5 stop o.dev.bob -> o.ops.alice;") {
		t.Errorf("two rules: %s", got)
	}
}

func TestPlanCutoffHintsWrap(t *testing.T) {
	bob, alice, carol := mustAddr(t, "o.dev.bob"), mustAddr(t, "o.ops.alice"), mustAddr(t, "o.dev.carol")
	mail := []listset.Verb{listset.Mail}
	low := &policycheck.Lowering{
		File:       listset.GroupFile{Owner: "o", Rules: []listset.FileRule{{Verbs: mail, From: "dev", To: "ops", Effect: listset.Deny}}},
		Rules:      []policycheck.EntryPos{{Line: 5, Col: 5, Note: strings.Repeat("why ", 25)[:99] + "."}},
		Exceptions: nil,
	}
	denied := listset.ListSet{Owner: "o", Rules: []listset.GroupRule{{From: "o.dev", To: "o.ops", Verbs: mail, Effect: listset.Deny}}}
	file := "/home/someone/work/projects/mash/policies/production/owner-policy.json"
	cuts := []policycutoff.Cut{{From: bob, To: alice, Count: 1}, {From: carol, To: alice, Count: 1}}
	lines := cutoffHints(file, cuts, denied, newEntryLocator(low))
	lines = append(lines, cutoffHints(file, cuts, listset.ListSet{Owner: "o"}, nil)...)
	text := strings.Join(lines, "\n")
	if !strings.Contains(text, "hint: the deny rule") || !strings.Contains(text, "hint: to cut it off anyway, run:") {
		t.Fatalf("hints missing:\n%s", text)
	}
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "  {") || strings.HasPrefix(l, "  mashctl ") {
			continue // the JSON and the command to paste stay on one line
		}
		if len(l) > 80 {
			t.Errorf("%d columns: %q", len(l), l)
		}
	}
}

func TestFindRuleVerbsAndWildcard(t *testing.T) {
	m, p := listset.Mail, listset.Prompt
	low := &policycheck.Lowering{
		File: listset.GroupFile{Owner: "o", Rules: []listset.FileRule{
			{Verbs: []listset.Verb{m}, From: "ops", To: "*"},
			{Verbs: []listset.Verb{m}, From: "ops", To: "dev"},
			{Verbs: []listset.Verb{p}, From: "ops", To: "dev"},
		}},
		Rules: []policycheck.EntryPos{{Line: 3, Col: 3}, {Line: 4, Col: 3}, {Line: 5, Col: 3}},
	}
	l := newEntryLocator(low)
	// two rules merge into one view entry; the change added prompt, which only the second one holds
	pos, ok := l.findRule("ops", "dev", false, []string{"prompt"})
	if !ok || pos.Line != 5 {
		t.Errorf("added verb: %v %v", pos, ok)
	}
	pos, ok = l.findRule("ops", "dev", false, nil)
	if !ok || pos.Line != 4 {
		t.Errorf("no added verb: %v %v", pos, ok)
	}
	// the view collapses "*" on the from side only: an "ops -> *" rule is not the "ops -> dev" entry
	only := newEntryLocator(&policycheck.Lowering{
		File:  listset.GroupFile{Owner: "o", Rules: []listset.FileRule{{Verbs: []listset.Verb{m}, From: "ops", To: "*"}}},
		Rules: []policycheck.EntryPos{{Line: 3, Col: 3}}})
	if pos, ok := only.findRule("ops", "dev", false, []string{"mail"}); ok {
		t.Errorf("ops -> * found for ops -> dev: %v", pos)
	}
	from := newEntryLocator(&policycheck.Lowering{
		File:  listset.GroupFile{Owner: "o", Rules: []listset.FileRule{{Verbs: []listset.Verb{m}, From: "*", To: "dev"}}},
		Rules: []policycheck.EntryPos{{Line: 8, Col: 3}}})
	if pos, ok := from.findRule("ops", "dev", false, []string{"mail"}); !ok || pos.Line != 8 {
		t.Errorf("* -> dev not found: %v %v", pos, ok)
	}
	// an exact rule and a "*" rule merge; the wildcard one supplies the added verb and wins over the exact match
	both := newEntryLocator(&policycheck.Lowering{
		File: listset.GroupFile{Owner: "o", Rules: []listset.FileRule{
			{Verbs: []listset.Verb{m}, From: "ops", To: "dev"}, {Verbs: []listset.Verb{p}, From: "*", To: "dev"}}},
		Rules: []policycheck.EntryPos{{Line: 3, Col: 3}, {Line: 4, Col: 3}}})
	if pos, ok := both.findRule("ops", "dev", false, []string{"prompt"}); !ok || pos.Line != 4 {
		t.Errorf("the wildcard rule holding the added verb: %v %v", pos, ok)
	}
}

// An endpoint added after the first policy changes the compiled policy even when no rule, reach or reconnect shows
// it: the plan says it differs, as apply's comparison does.
func TestPlanServersAddedEndpointIsDifferent(t *testing.T) {
	p := newPlanFixture(t)
	// frank is in the directory but was not when generation 1 was made
	p.stateOf(showGroupFile(), strings.Fields("o.ops.alice o.ops.dave o.dev.bob o.dev.carol"), 1, 0, policyapply.StateApplied,
		showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answering("nats1", "nats2")
	p.file("policy.json", planSameFile)
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	if strings.Contains(out, "nothing differs") || !strings.Contains(out, "plan: 0 to add, 0 to change, 0 to remove; 10 pairs gain reach, 0 lose it\n") {
		t.Errorf("an added endpoint is not shown as a difference:\n%s", out)
	}
	jout, _, code := p.run("policy", "plan", "policy.json", "--json")
	var m struct {
		Different bool `json:"different"`
	}
	if code != 0 || json.Unmarshal([]byte(jout), &m) != nil || !m.Different {
		t.Errorf("--json exit %d: %s", code, jout)
	}
}

// A pending generation made from another file stops apply: apply_will_stop is true, and the warning points to
// finishing that generation, never to applying the proposed file.
func TestPlanServersPendingOtherFileStopsApply(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 2, "")
	p.answering("nats1", "nats2")
	ls, err := listset.Lower(showGroupFile(), strings.Fields(showEndpoints))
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
	p.file("same.json", planSameFile)
	p.file("other.json", planNewFile)
	stops := func(file string) (bool, string) {
		jout, _, code := p.run("policy", "plan", file, "--json")
		var m struct {
			Stop     bool     `json:"apply_will_stop"`
			Warnings []string `json:"warnings"`
		}
		if code != 0 || json.Unmarshal([]byte(jout), &m) != nil {
			t.Fatalf("%s --json exit %d: %s", file, code, jout)
		}
		return m.Stop, strings.Join(m.Warnings, "\n")
	}
	if stop, w := stops("same.json"); stop {
		t.Errorf("the same file stops apply: %s", w)
	}
	stop, w := stops("other.json")
	const want = "apply will stop: generation 2 is pending from another file"
	if !stop || !strings.Contains(w, want) {
		t.Errorf("stop=%v, warnings:\n%s", stop, w)
	}
	_, errb, _ := p.run("policy", "plan", "other.json")
	if !strings.Contains(errb, "warning: "+want+"\nhint: finish it first: mashctl policy apply --finish\n") {
		t.Errorf("stderr:\n%s", errb)
	}
}

// A file that compiles to the policy in force is not stopped by a pending generation made from another file: apply
// proves it in force first. The plan says nothing differs and apply will not stop.
func TestPlanServersPendingOtherIdenticalFileDoesNotStop(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 2, "")
	p.answering("nats1", "nats2")
	unlock, err := p.ledger.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = p.ledger.SetPendingJWT(listset.Record{Generation: 2, Received: listset.Digest{4}, Content: listset.Digest{9}, Signed: listset.Digest{6}}, p.jwtFor(2))
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	p.file("same.json", planSameFile)
	out, errb, code := p.run("policy", "plan", "same.json")
	if code != 0 || strings.Contains(out+errb, "apply will stop") || strings.Contains(out+errb, "pending from another file") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	jout, _, code := p.run("policy", "plan", "same.json", "--json")
	var m struct {
		Different bool `json:"different"`
		Stop      bool `json:"apply_will_stop"`
	}
	if code != 0 || json.Unmarshal([]byte(jout), &m) != nil || m.Different || m.Stop {
		t.Errorf("--json exit %d: %s", code, jout)
	}
}

// A server that answered on the wrong generation is shown, whether or not every server answered; an incomplete set is
// said as well, after it.
func TestPlanServersIncompleteSetKeepsMismatch(t *testing.T) {
	p := newPlanFixture(t)
	p.incomplete = true
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p.answeringAt(map[string]*uint64{"nats2": gp(3)}, "nats1", "nats2")
	p.file("policy.json", planSameFile)
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	const mismatch = "warning: generation 1 is not in force on every server (on 1 of 2 servers)\n"
	const set = "warning: the servers that answered may not be all the cluster has; a server that never answered is not shown\n"
	i, j := strings.Index(errb, mismatch), strings.Index(errb, set)
	if i < 0 || j < i || !strings.Contains(errb[i:j], "nats2") {
		t.Errorf("stderr:\n%s", errb)
	}
	// every server on the generation: only the incomplete-set warning
	p2 := newPlanFixture(t)
	p2.incomplete = true
	p2.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
	p2.answering("nats1", "nats2")
	p2.file("policy.json", planSameFile)
	_, errb, _ = p2.run("policy", "plan", "policy.json")
	if strings.Contains(errb, "is not in force on every server") || !strings.Contains(errb, set) {
		t.Errorf("stderr:\n%s", errb)
	}
	// every answering server on the generation, one recorded server silent (no generation): the silent one is unknown,
	// not a mismatch
	p3 := newPlanFixture(t)
	p3.incomplete = true
	p3.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)}, showServer{"nats3", gp(1)})
	p3.answering("nats1", "nats2")
	p3.file("policy.json", planSameFile)
	_, errb, code = p3.run("policy", "plan", "policy.json")
	if code != 0 || strings.Contains(errb, "is not in force on every server") || !strings.Contains(errb, set) {
		t.Errorf("exit %d, stderr:\n%s", code, errb)
	}
}

// The limits the servers did report are kept when another is silent: the size check uses them, and the plan still says
// the silent server's are unknown.
func TestPlanServersPartialLimitsSizeCheck(t *testing.T) {
	p := newPlanFixture(t)
	p.state(0, 0, "")
	p.answering("nats1")
	p.file("policy.json", planSameFile)
	prev := policyServersAnswering
	t.Cleanup(func() { policyServersAnswering = prev })
	partial := func(line int) {
		policyServersAnswering = func(ctx context.Context, cfg config.Config, env func(string) string, account string) (policyServerRecords, error) {
			r, err := prev(ctx, cfg, env, account)
			r.Limits = []listset.ServerLimits{{Server: "nats1", MaxConnectLine: line, MaxAccountJWT: 1 << 20}}
			r.LimitsErr = errors.New("1 of 2 servers answered")
			return r, err
		}
	}
	partial(300)
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 1 || !strings.Contains(errb, "connect line") || !strings.Contains(errb, "byte limit (user JWT") {
		t.Fatalf("the partial 300-byte limit should refuse: exit %d\n%s\n%s", code, out, errb)
	}
	partial(1 << 20)
	out, errb, code = p.run("policy", "plan", "policy.json")
	const warn = "warning: not every server's limits were read (1 of 2 servers answered)\n  the size check uses only those; a silent server may have smaller ones\n"
	if code != 0 || !strings.Contains(errb, warn) || strings.Contains(errb, "nats-server defaults") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	// none reported: the defaults, with the reason
	policyServersAnswering = func(ctx context.Context, cfg config.Config, env func(string) string, account string) (policyServerRecords, error) {
		r, err := prev(ctx, cfg, env, account)
		r.LimitsErr = errors.New("no server answered")
		return r, err
	}
	_, errb, code = p.run("policy", "plan", "policy.json")
	if code != 0 || !strings.Contains(errb, "warning: the servers' limits were not read (no server answered)\n  the size check uses the nats-server defaults") {
		t.Errorf("exit %d\n%s", code, errb)
	}
}

// A lowered deny rule whose ends are "*" (from "ops -> *"; lowering expands a "*" from into one rule per group) denies the pair too, so an allow exception is
// not offered for it (#2383).
func TestDeniedByEntryWildcardRule(t *testing.T) {
	addr := func(s string) sap.Address {
		a, err := sap.ParseAddress(s)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	for _, r := range []listset.GroupRule{
		{From: "o.ops", To: "*", Verbs: []listset.Verb{listset.Mail}, Effect: listset.Deny},
	} {
		if !deniedByEntry(listset.ListSet{Rules: []listset.GroupRule{r}}, addr("o.ops.alice"), addr("o.dev.bob")) {
			t.Errorf("%s -> %s deny not found", r.From, r.To)
		}
	}
	other := listset.GroupRule{From: "o.qa", To: "*", Verbs: []listset.Verb{listset.Mail}, Effect: listset.Deny}
	if deniedByEntry(listset.ListSet{Rules: []listset.GroupRule{other}}, addr("o.ops.alice"), addr("o.dev.bob")) {
		t.Error("an unrelated deny matched")
	}
}

// A note is quoted once, as check prints it: a newline is `\n`, not a doubly escaped `\x0a`, and a long note is not cut.
func TestChangeLinesNoteQuotedOnce(t *testing.T) {
	long := strings.Repeat("word ", 80) + "end"
	ls := changeLines(planChange{Action: "add", Kind: "rule", From: "a", To: "b", Verbs: []string{"mail"}, Note: "a\nb " + long}, "policy.json")
	text := strings.Join(ls, "\n")
	if !strings.Contains(text, `note: "a\nb word`) || strings.Contains(text, `\x0a`) || strings.Contains(text, `\\`) {
		t.Errorf("note not quoted once:\n%s", text)
	}
	if !strings.Contains(strings.Join(strings.Fields(text), " "), "word end\"") {
		t.Errorf("a long note was cut:\n%s", text)
	}
}

// A file with the content in force is not refused on size when a server limit has fallen below its estimate: apply
// proves the generation again and writes no JWT (#2363). A changed file is still refused.
func TestPlanServersUnchangedFileSkipsSizeRefusal(t *testing.T) {
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
	p.answering("nats1")
	p.file("same.json", planSameFile)
	p.file("other.json", planNewFile)
	p.withLimits(listset.ServerLimits{Server: "nats1", MaxConnectLine: 300, MaxAccountJWT: 1 << 20})
	out, errb, code := p.run("policy", "plan", "same.json")
	if code != 0 || strings.Contains(out+errb, "connect line") {
		t.Errorf("the unchanged file is refused on size: exit %d\n%s\n%s", code, out, errb)
	}
	out, errb, code = p.run("policy", "plan", "other.json")
	if code != 1 || !strings.Contains(errb, "connect line") {
		t.Errorf("a changed file should still be refused on size: exit %d\n%s\n%s", code, out, errb)
	}
}

// A plan refused for size says so in two lines, each under 80 columns, with the second indented under the first, and
// the hint last.
func TestPlanRefusedSizeIsTwoShortLines(t *testing.T) {
	var gf listset.GroupFile
	if err := json.Unmarshal([]byte(planChangedFile), &gf); err != nil {
		t.Fatal(err)
	}
	ls, err := listset.Lower(gf, strings.Fields(showEndpoints))
	if err != nil {
		t.Fatal(err)
	}
	c, err := listset.Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	plan := listset.Plan{Refused: true, Refusals: []listset.Refusal{{Stage: listset.StageSize, Entry: "account", Reason: "over the limit"}}}
	for _, file := range []string{"policy.json", "policies/production-2026.json"} {
		var out, errb bytes.Buffer
		if code := planRefused(file, "o", plan, c, 100, 0, false, &out, &errb, nil, nil); code != 1 {
			t.Fatalf("exit %d", code)
		}
		lines := strings.Split(strings.TrimSuffix(errb.String(), "\n"), "\n")
		head, more, hint := -1, -1, -1
		for i, l := range lines {
			if len([]rune(l)) > 80 && !strings.HasPrefix(l, "hint:") {
				t.Errorf("line of %d columns: %q", len([]rune(l)), l)
			}
			switch {
			case strings.HasPrefix(l, "error: "+file+": the account that holds o is full"):
				head = i
			case strings.HasPrefix(l, "  it needs ") && strings.HasSuffix(l, "; nothing was changed"):
				more = i
			case strings.HasPrefix(l, "hint: "):
				hint = i
			}
		}
		if head < 0 || more != head+1 || hint != more+1 {
			t.Errorf("head %d, more %d, hint %d in:\n%s", head, more, hint, errb.String())
		}
		t.Logf("\n%s", errb.String())
	}
}

// Admin credentials that the server refuses, or that cannot be read, say what every other verb says, not that the
// policy state cannot be read.
func TestPlanServersAdminCredentials(t *testing.T) {
	p := newPlanFixture(t)
	p.file("policy.json", planSameFile)
	foreign := filepath.Join(t.TempDir(), "foreign.creds")
	writeForeignCreds(t, foreign, p.accountPub())
	missing := filepath.Join(t.TempDir(), "gone")
	for creds, what := range map[string]string{foreign: "the server refused the admin credentials", missing: "cannot read " + missing} {
		p.env["MASH_ADMIN_CREDS"] = creds
		for _, verb := range []string{"plan", "apply"} {
			out, errb, code := p.run("policy", verb, "policy.json")
			want := "error: " + what + "\nhint: mashctl doctor\n"
			if code != 1 || out != "" || unfold(errb) != want {
				t.Errorf("%s: %d %q %q, want %q", verb, code, out, errb, want)
			}
		}
	}
}
