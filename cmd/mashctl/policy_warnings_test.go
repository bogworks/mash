//go:build policy

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policylookback"
	"github.com/bogworks/mash/internal/sap"
)

// warningsFile triggers every warning of REQ-006 and REQ-007 the fixture can: a rule stated twice, a deny and an allow
// exception on one pair (deny wins), an allow exception under a rule that denies mail, and the group qa, which has an
// endpoint (o.qa.frank) and is in no rule.
const warningsFile = `{"schema":"mash.groups/1","owner":"o",
 "rules":[{"verbs":["mail"],"from":"ops","to":"dev"},
          {"verbs":["mail"],"from":"ops","to":"dev"},
          {"verbs":["mail"],"from":"dev","to":"ops","effect":"deny"}],
 "exceptions":[{"from":"o.ops.alice","to":"o.dev.carol","effect":"deny"},
               {"from":"o.ops.alice","to":"o.dev.carol","effect":"allow"},
               {"from":"o.dev.bob","to":"o.ops.dave","effect":"allow"}]}`

// warningsWant is one substring per warning case of warningsFile; every case must be present.
var warningsWant = []string{
	"repeated; ignored",
	"deny wins",
	"denies mail",
	"warning: group qa is in no rule",
}

// AT-017: warnings never stop. Every warning of REQ-006 and REQ-007 exits 0 or lets apply proceed; the only warning
// apply stops on is the cutoff (REQ-008).
func TestWarningsNeverStop(t *testing.T) {
	const stopper = "warning: apply will stop:"

	// judge: every warning line is an expected one, none is the stopper, and every case is present.
	judge := func(t *testing.T, text string, uncovered bool) {
		t.Helper()
		if strings.Contains(text, stopper) {
			t.Errorf("a warning stops apply:\n%s", text)
		}
		for _, l := range strings.Split(text, "\n") {
			l = strings.TrimSpace(l)
			if !strings.HasPrefix(l, "warning:") {
				continue
			}
			// The pre-policy warning (REQ-010) is allowed, not required: check reads the file alone.
			known := strings.Contains(l, "issued before this policy")
			for _, w := range warningsWant {
				known = known || strings.Contains(l, w)
			}
			if !known {
				t.Errorf("unexpected warning line %q", l)
			}
		}
		for _, w := range warningsWant {
			if !uncovered && strings.Contains(w, "in no rule") {
				continue
			}
			if !strings.Contains(text, w) {
				t.Errorf("missing %q in:\n%s", w, text)
			}
		}
	}

	setup := func(t *testing.T) (*planFixture, *fakeEngine) {
		t.Helper()
		p := newPlanFixture(t)
		// generation 1 opens every pair, so the file loses reach (stored mail is at risk) only where a test says so
		open := listset.GroupFile{Schema: listset.GroupsSchema, Owner: "o",
			Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail, listset.Prompt}, From: "*", To: "*"}}}
		p.stateOf(open, strings.Fields(showEndpoints), 1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)}, showServer{"nats2", gp(1)})
		p.answering("nats1", "nats2")
		p.withLimits(
			listset.ServerLimits{Server: "nats1", MaxConnectLine: 4096, MaxAccountJWT: 1 << 20},
			listset.ServerLimits{Server: "nats2", MaxConnectLine: 4096, MaxAccountJWT: 1 << 20})
		p.file("warn.json", warningsFile)
		withLookBack(t, policylookback.Result{})
		f := &fakeEngine{st: appliedStatus()}
		useEngine(t, f)
		return p, f
	}

	cases := []struct {
		name  string
		args  []string
		calls int // engine calls wanted
	}{
		{"check", []string{"policy", "check", "warn.json"}, 0},
		{"plan", []string{"policy", "plan", "warn.json"}, 0},
		{"plan json", []string{"policy", "plan", "warn.json", "--json"}, 0},
		{"apply dry run", []string{"policy", "apply", "warn.json", "--dry-run"}, 1},
		{"apply", []string{"policy", "apply", "warn.json"}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, f := setup(t)
			out, errb, code := p.run(c.args...)
			if code != 0 {
				t.Fatalf("exit %d\n%s\n%s", code, out, errb)
			}
			if f.calls != c.calls {
				t.Errorf("engine calls %d, want %d", f.calls, c.calls)
			}
			text := out + "\n" + errb
			if c.name == "plan json" {
				var m struct {
					Warnings []string `json:"warnings"`
				}
				if err := json.Unmarshal([]byte(out), &m); err != nil {
					t.Fatalf("not JSON: %v\n%s", err, out)
				}
				text = "warning: " + strings.Join(m.Warnings, "\nwarning: ") + "\n" + errb
			}
			// check reads the file alone, so it cannot know that qa has an endpoint
			judge(t, text, c.name != "check")
		})
	}

	// the counter-case: recent Bob-to-Alice mail the file would cut off is the one warning that stops apply.
	t.Run("cutoff is the only stopper", func(t *testing.T) {
		p, f := setup(t)
		addr := func(s string) sap.Address {
			a, err := sap.ParseAddress(s)
			if err != nil {
				t.Fatal(err)
			}
			return a
		}
		withLookBack(t, policylookback.Result{Pairs: []policylookback.Pair{
			{From: addr("o.dev.bob"), To: addr("o.ops.alice"), Count: 4, Newest: time.Now()}}})
		out, errb, code := p.run("policy", "plan", "warn.json")
		if code != 0 || !strings.Contains(out+errb, stopper) {
			t.Fatalf("plan: exit %d, want a %q line\n%s\n%s", code, stopper, out, errb)
		}
		out, errb, code = p.run("policy", "apply", "warn.json")
		if code != 1 || f.calls != 0 || !strings.Contains(errb, "would lose mail") {
			t.Fatalf("apply: exit %d, calls %d\n%s\n%s", code, f.calls, out, errb)
		}
	})
}
