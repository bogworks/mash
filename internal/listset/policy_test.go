package listset

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// templateOf is the endpoint template of the first sender of group (the endpoints of a group differ only by the lines
// that carry the sender's name and by their exceptions).
func templateOf(c *Compiled, group string) EndpointTemplate {
	for _, e := range c.Endpoints {
		if strings.HasPrefix(e.Sender, group+".") {
			return e
		}
	}
	return EndpointTemplate{}
}

// withoutEndpoint is everything of c but the endpoint of sender, for a digest that must not move when only that
// sender changes.
func withoutEndpoint(c *Compiled, sender string) *Compiled {
	out := &Compiled{Owner: c.Owner}
	for _, e := range c.Endpoints {
		if e.Sender != sender {
			out.Endpoints = append(out.Endpoints, e)
		}
	}
	return out
}

// Under a policy a deny exception adds its deny lines to its own sender's template and changes no other template
// (REQ-004: narrowing is a template change; nothing is revoked and no credential is issued).
func TestPolicyDenyExceptionChangesOnlyItsEndpoint(t *testing.T) {
	_, before := lowerCompile(t, acmeFile())
	for _, e := range before.Endpoints {
		if len(e.Permissions.Pub.Deny)+len(e.Permissions.Sub.Deny) != 0 {
			t.Errorf("%s has deny lines before any exception: %+v", e.Sender, e.Permissions)
		}
	}

	g := acmeFile()
	g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny}}
	_, after := lowerCompile(t, g)

	// An exception covers mail and prompt only: no status or heartbeat deny line.
	got := slices.Clone(endpointOf(after, "acme.ops.alice").Permissions.Pub.Deny)
	slices.Sort(got)
	if want := []string{"agents.mail.acme.dev.carol", "agents.prompt.acme.dev.carol"}; !slices.Equal(got, want) {
		t.Errorf("alice publish deny: %v, want %v", got, want)
	}
	if d := endpointOf(after, "acme.ops.alice").Permissions.Sub.Deny; len(d) != 0 {
		t.Errorf("alice subscribe deny: %v, want none under a policy", d)
	}
	// Every other endpoint: byte-identical.
	for _, who := range []string{"acme.dev.dave", "acme.ops.bob", "acme.dev.carol"} {
		if !reflect.DeepEqual(endpointOf(before, who), endpointOf(after, who)) {
			t.Errorf("endpoint %s changed", who)
		}
	}
	// The digest of everything but alice does not move; the whole does.
	if DigestCompiled(withoutEndpoint(before, "acme.ops.alice")) != DigestCompiled(withoutEndpoint(after, "acme.ops.alice")) {
		t.Error("the compiled digest of the other endpoints moved")
	}
	if DigestCompiled(before) == DigestCompiled(after) {
		t.Error("alice's change is not in the compiled digest")
	}
	// And the plan says the same: one changed endpoint, nobody revoked or issued.
	old, _ := lowerCompile(t, acmeFile())
	next, _ := lowerCompile(t, g)
	p := DryRun(&old, next, nil)
	if p.Refused {
		t.Fatalf("refused: %+v", p.Refusals)
	}
	if len(p.Endpoints) != 1 || p.Endpoints[0].Sender != "acme.ops.alice" || p.Endpoints[0].Change != EndpointChanged || len(p.Revoke) != 0 || len(p.FirstCredential) != 0 {
		t.Errorf("endpoints %+v revoke %v first %v", p.Endpoints, p.Revoke, p.FirstCredential)
	}
}

// Without rules (shape A) a sender with no deny entry has no deny line.
func TestNoPolicyNoDenyLines(t *testing.T) {
	ls := ListSet{
		Owner:    "acme",
		Switches: switches("acme.ops", Shared, Shared, Shared, Shared),
		Senders:  []SenderLists{{Sender: "acme.ops.alice"}, {Sender: "acme.ops.bob"}},
	}
	c, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range c.Endpoints {
		if len(e.Permissions.Pub.Deny)+len(e.Permissions.Sub.Deny) != 0 {
			t.Errorf("deny lines without a deny: %+v", e)
		}
	}
}

// For a heartbeat rule From is the observer and To the endpoint seen: a subscribe line on From's template.
func TestHeartbeatRuleObserverSide(t *testing.T) {
	closed := append(switches("acme.dev", Closed, Closed, Closed, Closed), switches("acme.ops", Closed, Closed, Closed, Closed)...)
	mk := func(to string) *Compiled {
		ls := ListSet{
			Owner: "acme", Switches: closed,
			Senders: []SenderLists{{Sender: "acme.dev.carol"}, {Sender: "acme.dev.dave"}, {Sender: "acme.ops.alice"}, {Sender: "acme.ops.bob"}},
			Rules:   []GroupRule{{From: "acme.ops", To: to, Verbs: []Verb{Heartbeat}}},
		}
		c, err := Compile(ls)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	named := []string{"acme.ops.alice", "acme.ops.bob", "acme.dev.carol", "acme.dev.dave"}

	c := mk("acme.dev")
	ops, dev := templateOf(c, "acme.ops").Permissions, templateOf(c, "acme.dev").Permissions
	if !slices.Contains(ops.Sub.Allow, "agents.hb.acme.dev.*") {
		t.Errorf("observer ops has no subscribe line for dev: %v", ops.Sub.Allow)
	}
	for _, l := range dev.Sub.Allow {
		if strings.HasPrefix(l, "agents.hb.acme.ops.") {
			t.Errorf("the endpoint's group dev got the line %q: the rule is the observer's", l)
		}
	}
	// Each endpoint still publishes its own heartbeat, a fixed line.
	for _, tp := range []string{"agents.hb.acme.ops.alice"} {
		if !slices.Contains(ops.Pub.Allow, tp) {
			t.Errorf("ops template lost its own heartbeat publish: %v", ops.Pub.Allow)
		}
	}
	if r := reachOfT(t, c, "acme.ops.alice", named); !slices.Equal(r[Heartbeat], []string{"acme.dev.carol", "acme.dev.dave"}) {
		t.Errorf("alice watches %v", r[Heartbeat])
	}
	if r := reachOfT(t, c, "acme.dev.carol", named); len(r[Heartbeat]) != 0 {
		t.Errorf("carol watches %v: the rule gives dev nothing", r[Heartbeat])
	}

	c = mk("*")
	if !slices.Contains(templateOf(c, "acme.ops").Permissions.Sub.Allow, "agents.hb.acme.*.*") {
		t.Errorf("to \"*\" has no agents.hb.acme.*.* line: %v", templateOf(c, "acme.ops").Permissions.Sub.Allow)
	}
	if r := reachOfT(t, c, "acme.ops.alice", named); len(r[Heartbeat]) != 4 {
		t.Errorf("alice watches %v", r[Heartbeat])
	}
}

// From "*" is written onto the template of every group that has an endpoint; To "*" alone is agents.<verb>.<owner>.*.*.
func TestRuleFromStarAndToStar(t *testing.T) {
	endpoints := append(slices.Clone(acmeEndpoints), "acme.qa.zed")
	lower := func(rules ...FileRule) (ListSet, *Compiled) {
		ls, err := Lower(GroupFile{Schema: GroupsSchema, Owner: "acme", Rules: rules}, endpoints)
		if err != nil {
			t.Fatal(err)
		}
		c, err := Compile(ls)
		if err != nil {
			t.Fatal(err)
		}
		return ls, c
	}
	named := []string{"acme.ops.alice", "acme.dev.carol", "acme.dev.dave", "acme.qa.zed"}

	// From "*" with a specific to: every group with an endpoint, the owner's three, and no group without one.
	ls, c := lower(FileRule{Verbs: []Verb{Mail, Prompt}, From: "*", To: "dev"})
	var froms []string
	for _, r := range ls.Rules {
		if r.To == "acme.dev" && slices.Contains(r.Verbs, Mail) {
			froms = append(froms, r.From)
		}
	}
	if !slices.Equal(froms, []string{"acme.dev", "acme.ops", "acme.qa"}) {
		t.Fatalf("mail rules to dev come from %v", froms)
	}
	for _, g := range []string{"acme.dev", "acme.ops", "acme.qa"} {
		pub := templateOf(c, g).Permissions.Pub.Allow
		for _, l := range []string{"agents.mail.acme.dev.*", "agents.prompt.acme.dev.*"} {
			if !slices.Contains(pub, l) {
				t.Errorf("%s template has no %q: %v", g, l, pub)
			}
		}
		if slices.Contains(pub, "agents.mail.acme.*.*") {
			t.Errorf("%s template has the to-everyone line", g)
		}
	}
	for _, who := range []string{"acme.ops.alice", "acme.dev.carol", "acme.qa.zed"} {
		r := reachOfT(t, c, who, named)
		if !slices.Equal(r[Mail], []string{"acme.dev.carol", "acme.dev.dave"}) {
			t.Errorf("%s mail reach: %v", who, r[Mail])
		}
	}
	if err := Check(ls, c); err != nil {
		t.Fatal(err)
	}

	// To "*" alone: one line to every group.
	ls, c = lower(FileRule{Verbs: []Verb{Mail}, From: "ops", To: "*"})
	if !slices.Contains(templateOf(c, "acme.ops").Permissions.Pub.Allow, "agents.mail.acme.*.*") {
		t.Errorf("ops template: %v", templateOf(c, "acme.ops").Permissions.Pub.Allow)
	}
	if slices.Contains(templateOf(c, "acme.dev").Permissions.Pub.Allow, "agents.mail.acme.*.*") {
		t.Error("dev got ops's line")
	}
	if r := reachOfT(t, c, "acme.ops.alice", named); len(r[Mail]) != 4 {
		t.Errorf("alice mail reach: %v", r[Mail])
	}
	if err := Check(ls, c); err != nil {
		t.Fatal(err)
	}

	// From "*" to "*": every group gets the line.
	_, c = lower(FileRule{Verbs: []Verb{Prompt}, From: "*", To: "*"})
	for _, g := range []string{"acme.dev", "acme.ops", "acme.qa"} {
		if !slices.Contains(templateOf(c, g).Permissions.Pub.Allow, "agents.prompt.acme.*.*") {
			t.Errorf("%s template has no agents.prompt.acme.*.*", g)
		}
	}
}

// The plan and Explain list, for every exception, the verbs it really gains or loses for its pair.
func TestExceptionImpact(t *testing.T) {
	endpoints := append(slices.Clone(acmeEndpoints), "acme.qa.zed")
	g := acmeFile()
	g.Exceptions = []FileException{
		{From: "acme.ops.alice", To: "acme.qa.zed", Effect: ExceptionAllow},   // mail and prompt are closed to qa
		{From: "acme.ops.alice", To: "acme.dev.erin", Effect: ExceptionAllow}, // the rules already give mail and prompt
		{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny},
		{From: "acme.ops.bob", To: "acme.ops.alice", Effect: ExceptionDeny}, // mail and prompt are closed inside ops: nothing to lose
	}
	ls, err := Lower(g, endpoints)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	old, err := Lower(acmeFile(), endpoints)
	if err != nil {
		t.Fatal(err)
	}
	p := DryRun(&old, ls, nil)
	if p.Refused {
		t.Fatalf("refused: %+v", p.Refusals)
	}
	var got []string
	for _, e := range p.Exceptions {
		got = append(got, e.Detail)
	}
	want := []string{
		"acme.ops.alice to acme.dev.carol: deny loses mail, prompt",
		"acme.ops.alice to acme.dev.erin: allow gains nothing",
		"acme.ops.alice to acme.qa.zed: allow gains mail, prompt",
		"acme.ops.bob to acme.ops.alice: deny loses nothing",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("plan exceptions\n%q\nwant\n%q", got, want)
	}
	if !slices.Equal(p.Exceptions[2].Gains, []Verb{Mail, Prompt}) || len(p.Exceptions[2].Loses) != 0 || p.Exceptions[2].Effect != ExceptionAllow {
		t.Errorf("zed row: %+v", p.Exceptions[2])
	}
	if !slices.Equal(p.Exceptions[0].Loses, []Verb{Mail, Prompt}) || p.Exceptions[0].Gains == nil || len(p.Exceptions[0].Gains) != 0 {
		t.Errorf("carol row: %+v", p.Exceptions[0])
	}

	// Without exceptions the field is empty (and absent from the JSON).
	if p := DryRun(&old, old, nil); len(p.Exceptions) != 0 {
		t.Errorf("exceptions without any: %+v", p.Exceptions)
	}
	// A refused plan carries none.
	bad := cloneListSet(ls)
	bad.Rules[0].To = "acme.*"
	if p := DryRun(&old, bad, nil); !p.Refused || p.Exceptions != nil {
		t.Errorf("refused plan: %+v", p)
	}

	// Explain names the exception for the pair, and says it in the details of the verbs it decides.
	e, err := Explain(ls, c, "acme.ops.alice", "acme.qa.zed")
	if err != nil {
		t.Fatal(err)
	}
	if e.Exception == nil || e.Exception.Detail != want[2] {
		t.Fatalf("exception: %+v", e.Exception)
	}
	for _, v := range e.Verbs {
		if v.Reason == ReasonAllow && !strings.Contains(v.Detail, "allow gains mail, prompt") {
			t.Errorf("%s detail: %q", v.Verb, v.Detail)
		}
	}
	// Status and heartbeat never cite an exception under a policy.
	for _, v := range e.Verbs {
		if (v.Verb == Status || v.Verb == Heartbeat) && (v.Reason == ReasonAllow || v.Reason == ReasonDeny || strings.Contains(v.Detail, "exception")) {
			t.Errorf("%s cites an exception: %+v", v.Verb, v)
		}
	}
	e, err = Explain(ls, c, "acme.ops.alice", "acme.dev.carol")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range e.Verbs {
		if (v.Verb == Status || v.Verb == Heartbeat) && (!v.Allowed || v.Reason != ReasonRule) {
			t.Errorf("deny exception changed %s: %+v", v.Verb, v)
		}
	}
	if e.Exception == nil || e.Exception.Detail != want[0] || !strings.Contains(e.Verbs[0].Detail, "deny loses mail, prompt") {
		t.Errorf("deny: %+v %q", e.Exception, e.Verbs[0].Detail)
	}
	e, err = Explain(ls, c, "acme.ops.alice", "acme.dev.dave")
	if err != nil {
		t.Fatal(err)
	}
	if e.Exception != nil {
		t.Errorf("no exception names dave: %+v", e.Exception)
	}
}
