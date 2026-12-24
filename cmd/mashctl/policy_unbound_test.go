//go:build policy

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

func TestUnboundWarningText(t *testing.T) {
	if got := unboundWarning(nil, false, true, true); got != nil {
		t.Errorf("none: %q", got)
	}
	one := strings.Join(unboundWarning([]string{"o.dev.bob"}, false, true, true), "\n")
	if want := "warning: 1 endpoint issued before this policy is not bound by it\n  o.dev.bob\nhint: mashctl endpoint reissue o.dev.bob"; one != want {
		t.Errorf("singular:\n%s", one)
	}
	two := strings.Join(unboundWarning([]string{"o.a.x", "o.b.y"}, false, false, false), "\n")
	if want := "2 endpoints issued before this policy are not bound by it\n  o.a.x\n  o.b.y"; two != want {
		t.Errorf("plural, no prefix, no hint:\n%s", two)
	}
	var names []string
	for i := 0; i < 13; i++ {
		names = append(names, fmt.Sprintf("o.g.e%02d", i))
	}
	got := unboundWarning(names, false, true, true)
	if len(got) != 1+10+1+1 || got[0] != "warning: 13 endpoints issued before this policy are not bound by it" ||
		got[10] != "  o.g.e09" || got[11] != "  and 3 more" || got[12] != "hint: mashctl endpoint reissue o.g.e00" {
		t.Errorf("over ten:\n%s", strings.Join(got, "\n"))
	}
	all := unboundWarning(names, true, true, true)
	if len(all) != 1+13+1 || strings.Contains(strings.Join(all, "\n"), "more") || all[13] != "  o.g.e12" {
		t.Errorf("--detail:\n%s", strings.Join(all, "\n"))
	}
}

// issuedAs re-records the issue record of a seeded endpoint with the generation and tags a case needs.
func issuedAs(t *testing.T, s *showEnv, name string, gen int, tags ...string) {
	t.Helper()
	a, err := sap.ParseAddress(name)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := s.record(a)
	if !ok {
		t.Fatalf("no record of %s", name)
	}
	rec, found, err := s.adminOf().IssuedByKey(context.Background(), r.User)
	if err != nil || !found {
		t.Fatalf("issue record of %s: %v %v", name, found, err)
	}
	rec.Generation, rec.Tags = gen, append([]string{}, tags...)
	if err := s.adminOf().RecordIssued(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
}

// revokeBeforeIssue makes the account JWT the next state() commits revoke the current user key of an endpoint one
// second before its issue record: the migration's step 4.
func revokeBeforeIssue(t *testing.T, s *showEnv, name string) {
	t.Helper()
	a, err := sap.ParseAddress(name)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := s.record(a)
	if !ok {
		t.Fatalf("no record of %s", name)
	}
	rec, found, err := s.adminOf().IssuedByKey(context.Background(), r.User)
	if err != nil || !found {
		t.Fatalf("issue record of %s: %v %v", name, found, err)
	}
	at, err := time.Parse(time.RFC3339, rec.IssuedAt)
	if err != nil {
		t.Fatal(err)
	}
	prev := s.inForceEdit
	edit := showRevokeKeyAt(r.User, at.Unix()-1)
	s.inForceEdit = func(c *jwt.AccountClaims) {
		if prev != nil {
			prev(c)
		}
		edit(c)
	}
}

// unboundShowEnv has a policy in force and three endpoints: bob made before any policy, carol migrated and her old
// key revoked, dave made under generation 3.
func unboundShowEnv(t *testing.T, servers ...showServer) *showEnv {
	t.Helper()
	s := newShowEnv(t, true)
	for _, n := range []string{"o.dev.bob", "o.dev.carol", "o.dev.dave"} {
		a, _ := sap.ParseAddress(n)
		s.seed(a)
	}
	issuedAs(t, s, "o.dev.carol", 0, store.IssuedTagResigned)
	issuedAs(t, s, "o.dev.dave", 3)
	revokeBeforeIssue(t, s, "o.dev.carol")
	s.state(3, 0, policyapply.StateApplied, servers...)
	s.answering()
	return s
}

func TestShowWarnsOfUnboundEndpoints(t *testing.T) {
	s := unboundShowEnv(t)
	_, errb, code := s.run("policy", "show")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	want := "warning: 1 endpoint issued before this policy is not bound by it\n  o.dev.bob\nhint: mashctl endpoint reissue o.dev.bob\n"
	if !strings.Contains(errb, want) {
		t.Errorf("stderr:\n%s", errb)
	}
	out, _, code := s.run("policy", "show", "--json")
	var m struct {
		Unbound []string `json:"unbound"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &m) != nil || len(m.Unbound) != 1 || m.Unbound[0] != "o.dev.bob" {
		t.Errorf("--json exit %d: %s", code, out)
	}
}

// A migrated endpoint is named until step 4 revokes its old key.
func TestShowNamesMigratedEndpointUntilStep4(t *testing.T) {
	s := newShowEnv(t, true)
	a, _ := sap.ParseAddress("o.dev.carol")
	s.seed(a)
	issuedAs(t, s, "o.dev.carol", 0, store.IssuedTagResigned)
	s.state(3, 0, policyapply.StateApplied)
	s.answering()
	_, errb, code := s.run("policy", "show")
	if code != 0 || !strings.Contains(errb, "  o.dev.carol\nhint: mashctl endpoint reissue o.dev.carol\n") {
		t.Errorf("exit %d stderr:\n%s", code, errb)
	}
}

func TestShowReadFailureIsSaidInTextAndJSON(t *testing.T) {
	s := unboundShowEnv(t)
	s.showSetServerJWTs(map[string]string{"nats1": "not-a-jwt", "nats2": "not-a-jwt"})
	_, errb, code := s.run("policy", "show")
	if code != 0 || !strings.Contains(errb, "warning: could not tell which endpoints the policy does not bind:") {
		t.Fatalf("exit %d stderr:\n%s", code, errb)
	}
	for _, l := range strings.Split(errb, "\n") {
		if len(l) > 80 {
			t.Errorf("line over 80 columns: %q", l)
		}
	}
	out, _, code := s.run("policy", "show", "--json")
	var m struct {
		Unbound      []string `json:"unbound"`
		UnboundError string   `json:"unbound_error"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &m) != nil || m.UnboundError == "" || len(m.Unbound) != 0 {
		t.Errorf("--json exit %d: %s", code, out)
	}
}

func TestShowNoUnboundWarningWhenAllBound(t *testing.T) {
	s := unboundShowEnv(t)
	issuedAs(t, s, "o.dev.bob", 2)
	out, errb, code := s.run("policy", "show", "--json")
	if code != 0 || strings.Contains(errb, "not bound by it") || strings.Contains(out, `"unbound"`) {
		t.Errorf("exit %d\nstdout %s\nstderr %s", code, out, errb)
	}
}

func TestShowNoUnboundWarningWithoutPolicy(t *testing.T) {
	s := newShowEnv(t, true)
	a, _ := sap.ParseAddress("o.dev.bob")
	s.seed(a)
	s.answering()
	_, errb, code := s.run("policy", "show")
	if code != 0 || strings.Contains(errb, "not bound by it") || strings.Contains(errb, "could not tell") {
		t.Errorf("exit %d stderr:\n%s", code, errb)
	}
}

func TestPlanAndApplyDryRunWarnOfUnboundEndpoints(t *testing.T) {
	p := newPlanFixture(t) // five endpoints seeded as issued before any policy
	issuedAs(t, p.showEnv, "o.ops.alice", 2)
	issuedAs(t, p.showEnv, "o.ops.dave", 0, store.IssuedTagResigned)
	p.state(0, 0, "")
	p.answeringAt(map[string]*uint64{"nats1": gp(0), "nats2": gp(0)}, "nats1", "nats2")
	p.file("policy.json", planSameFile)
	_, errb, code := p.run("policy", "plan", "policy.json")
	// dave is migrated and no revocation of his old key is known, so he is named too; plan has no hint line.
	want := "warning: 4 endpoints issued before this policy are not bound by it\n  o.dev.bob\n  o.dev.carol\n  o.ops.dave\n  o.qa.frank\n"
	if code != 0 || !strings.Contains(errb, want) || strings.Contains(errb, "hint: mashctl endpoint reissue") {
		t.Errorf("plan exit %d stderr:\n%s", code, errb)
	}
	out, _, code := p.run("policy", "plan", "policy.json", "--json")
	var m struct {
		Warnings []string `json:"warnings"`
		Unbound  []string `json:"unbound"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &m) != nil || strings.Join(m.Unbound, ",") != "o.dev.bob,o.dev.carol,o.ops.dave,o.qa.frank" {
		t.Fatalf("plan --json exit %d: %s", code, out)
	}
	n := 0
	for _, w := range m.Warnings {
		if strings.Contains(w, "not bound by it") {
			n++
		}
		if strings.HasPrefix(w, "hint:") || strings.HasPrefix(w, "  o.") {
			t.Errorf("name or hint line in warnings: %q", w)
		}
	}
	if n != 1 {
		t.Errorf("warnings: %q", m.Warnings)
	}
	useEngine(t, &fakeEngine{st: policyapply.Status{State: policyapply.StateDryRun}})
	_, errb, code = p.run("policy", "apply", "policy.json", "--dry-run")
	if code != 0 || !strings.Contains(errb, want) {
		t.Errorf("apply --dry-run exit %d stderr:\n%s", code, errb)
	}
	out, _, code = p.run("policy", "apply", "policy.json", "--dry-run", "--json")
	m.Unbound = nil
	if code != 0 || json.Unmarshal([]byte(out), &m) != nil || len(m.Unbound) != 4 {
		t.Errorf("apply --dry-run --json exit %d: %s", code, out)
	}
}

func TestPlanReadFailureIsSaidInTextAndJSON(t *testing.T) {
	p := newPlanFixture(t)
	p.state(0, 0, "")
	p.showSetServerJWTs(map[string]string{"nats1": "not-a-jwt", "nats2": "not-a-jwt"})
	p.file("policy.json", planSameFile)
	_, errb, code := p.run("policy", "plan", "policy.json")
	if code != 0 || !strings.Contains(errb, "warning: could not tell which endpoints the policy does not bind:") {
		t.Fatalf("exit %d stderr:\n%s", code, errb)
	}
	out, _, code := p.run("policy", "plan", "policy.json", "--json")
	var m struct {
		Warnings []string `json:"warnings"`
		Unbound  []string `json:"unbound"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &m) != nil || len(m.Unbound) != 0 ||
		!strings.Contains(strings.Join(m.Warnings, "\n"), "could not tell which endpoints the policy does not bind: ") {
		t.Errorf("--json exit %d: %s", code, out)
	}
}

func TestPlanNoUnboundWarningWhenAllBound(t *testing.T) {
	p := newPlanFixture(t)
	for _, n := range strings.Fields(showEndpoints) {
		issuedAs(t, p.showEnv, n, 1)
	}
	p.state(0, 0, "")
	p.answeringAt(map[string]*uint64{"nats1": gp(0), "nats2": gp(0)}, "nats1", "nats2")
	p.file("policy.json", planSameFile)
	out, errb, code := p.run("policy", "plan", "policy.json", "--json")
	// A failed read names nothing either, so "could not tell" (in the JSON warnings and on stderr) fails the case too.
	if code != 0 || strings.Contains(errb+out, "not bound by it") || strings.Contains(errb+out, "could not tell") ||
		strings.Contains(out, `"unbound"`) {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
}

// A server that did not answer (one the ledger records included, when the set that answered looks complete), or gave
// no account record, leaves the revocations uncompared: show says it could not
// tell, and names nothing.
func TestShowCannotTellWithoutEveryServersRecord(t *testing.T) {
	for _, c := range []struct {
		name, want string
		set        func(*showEnv)
	}{
		{"no record", "server nats2 gave no account record", func(s *showEnv) {
			s.answeringAt(map[string]*uint64{"nats1": gp(3), "nats2": nil}, "nats1", "nats2")
		}},
		{"no answer", "not every server answered", func(s *showEnv) {
			s.incomplete = true
			s.answeringAt(map[string]*uint64{"nats1": gp(3)}, "nats1")
		}},
		{"recorded, no answer", "server nats2 did not answer", func(s *showEnv) {
			s.answeringAt(map[string]*uint64{"nats1": gp(3)}, "nats1")
		}},
	} {
		s := unboundShowEnv(t, showServer{"nats1", gp(3)}, showServer{"nats2", gp(3)})
		c.set(s)
		_, errb, code := s.run("policy", "show")
		flat := strings.Join(strings.Fields(errb), " ")
		if code != 0 || !strings.Contains(flat, "could not tell which endpoints the policy does not bind: "+c.want) ||
			strings.Contains(errb, "not bound by it") {
			t.Errorf("%s: exit %d stderr:\n%s", c.name, code, errb)
		}
		out, _, code := s.run("policy", "show", "--json")
		var m struct {
			Unbound      []string `json:"unbound"`
			UnboundError string   `json:"unbound_error"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &m) != nil || m.UnboundError != c.want || len(m.Unbound) != 0 {
			t.Errorf("%s --json: exit %d: %s", c.name, code, out)
		}
	}
}

// With system account credentials set, a failed read of the servers is "could not tell": the ledger does not stand in.
// Without them the servers cannot be asked, and the ledger is compared.
func TestShowFailedProbeIsNotReplacedByTheLedger(t *testing.T) {
	const why = "the servers could not be asked: connection refused"
	for _, set := range []bool{true, false} {
		s := unboundShowEnv(t)
		if set {
			s.writeConfig(`{"system_creds":"/x/sys.creds"}`)
		}
		old := policyServersAnswering
		t.Cleanup(func() { policyServersAnswering = old })
		policyServersAnswering = func(context.Context, config.Config, func(string) string, string) (policyServerRecords, error) {
			return policyServerRecords{}, errors.New("connection refused")
		}
		out, errb, code := s.run("policy", "show", "--json")
		var m struct {
			Unbound      []string `json:"unbound"`
			UnboundError string   `json:"unbound_error"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &m) != nil {
			t.Fatalf("set %v: exit %d\n%s\n%s", set, code, out, errb)
		}
		if set && (m.UnboundError != why || len(m.Unbound) != 0 || strings.Contains(errb, "not bound by it")) {
			t.Errorf("credentials set: %s\n%s", out, errb)
		}
		if !set && (m.UnboundError != "" || strings.Join(m.Unbound, ",") != "o.dev.bob") {
			t.Errorf("no credentials: %s\n%s", out, errb)
		}
	}
}

func TestShowSaysUnreadableDirectoryEntry(t *testing.T) {
	s := unboundShowEnv(t)
	js, err := jetstream.New(s.e.Conn(t, s.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(context.Background(), "o.dev.broken", []byte("not a record")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"policy", "show"}, {"policy", "show", "--json"}} {
		_, errb, code := s.run(args...)
		if code != 0 || !strings.Contains(errb, "warning: skipping directory record o.dev.broken:") {
			t.Errorf("%v: exit %d stderr:\n%s", args, code, errb)
		}
		for _, l := range strings.Split(errb, "\n") {
			if len(l) > 80 {
				t.Errorf("line over 80 columns: %q", l)
			}
		}
	}
}

func TestUnboundHintFitsEightyColumns(t *testing.T) {
	name := "o.dev." + strings.Repeat("a", 58)
	got := strings.Join(unboundWarning([]string{name}, false, true, true), "\n")
	for _, l := range strings.Split(got, "\n") {
		if len(l) >= 80 {
			t.Errorf("%d columns: %q", len(l), l)
		}
	}
	if !strings.HasSuffix(got, "\nhint: mashctl endpoint reissue\n    "+name) {
		t.Errorf("hint:\n%s", got)
	}
}

func TestFinishWarnsOfUnboundEndpoints(t *testing.T) {
	p := applyFixture(t) // five endpoints seeded as issued before any policy
	issuedAs(t, p.showEnv, "o.ops.alice", 2)
	want := "warning: 4 endpoints issued before this policy are not bound by it\n  o.dev.bob\n  o.dev.carol\n  o.ops.dave\n  o.qa.frank\n"
	for _, c := range []struct {
		args []string
		f    fakeEngine
	}{
		{nil, fakeEngine{st: appliedStatus()}},
		{[]string{"--dry-run"}, fakeEngine{st: policyapply.Status{State: policyapply.StateDryRun}, plan: &listset.Plan{}}},
	} {
		useEngine(t, &c.f)
		args := append([]string{"policy", "apply", "--finish"}, c.args...)
		_, errb, code := p.run(args...)
		if code != 0 || !strings.Contains(errb, want) || strings.Contains(errb, "hint: mashctl endpoint reissue") {
			t.Errorf("%v: exit %d stderr:\n%s", c.args, code, errb)
		}
		out, _, code := p.run(append(args, "--json")...)
		var m struct {
			Warnings []string `json:"warnings"`
			Unbound  []string `json:"unbound"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &m) != nil || strings.Join(m.Unbound, ",") != "o.dev.bob,o.dev.carol,o.ops.dave,o.qa.frank" ||
			strings.Join(m.Warnings, "\n") != "4 endpoints issued before this policy are not bound by it" {
			t.Errorf("%v --json: exit %d: %s", c.args, code, out)
		}
	}
	p.showSetServerJWTs(map[string]string{"nats1": "not-a-jwt", "nats2": "not-a-jwt"})
	useEngine(t, &fakeEngine{st: appliedStatus()})
	out, errb, code := p.run("--json", "policy", "apply", "--finish")
	if code != 0 || !strings.Contains(errb, "warning: could not tell which endpoints the policy does not bind:") ||
		!strings.Contains(out, "could not tell which endpoints the policy does not bind: ") || strings.Contains(out, `"unbound"`) {
		t.Errorf("failed read: exit %d\n%s\n%s", code, out, errb)
	}
}
