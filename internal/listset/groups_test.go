package listset

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const acmeJSON = `{"schema":"mash.groups/1","owner":"acme","generation":4,"base_generation":3,
 "rules":[{"verbs":["mail","prompt"],"from":"ops","to":"dev"},{"verbs":["status","heartbeat"],"from":"*","to":"*"}],
 "exceptions":[{"from":"acme.ops.alice","to":"acme.dev.erin","effect":"allow"}]}`

var acmeEndpoints = []string{"acme.ops.alice", "acme.ops.bob", "acme.dev.carol", "acme.dev.dave"}

func decodeAcme(t *testing.T) GroupFile {
	t.Helper()
	g, err := DecodeGroups([]byte(acmeJSON))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// acmeFile is the acme story without its exception.
func acmeFile() GroupFile {
	return GroupFile{
		Schema: GroupsSchema, Owner: "acme", Generation: 4, Base: 3,
		Rules: []FileRule{
			{Verbs: []Verb{Mail, Prompt}, From: "ops", To: "dev"},
			{Verbs: []Verb{Status, Heartbeat}, From: "*", To: "*"},
		},
	}
}

func lowerCompile(t *testing.T, g GroupFile) (ListSet, *Compiled) {
	t.Helper()
	ls, err := Lower(g, acmeEndpoints)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	c, err := Compile(ls)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return ls, c
}

func reachOfT(t *testing.T, c *Compiled, sender string, universe []string) map[Verb][]string {
	t.Helper()
	r, err := ReachOf(c, sender, universe)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDecodeGroups(t *testing.T) {
	g := decodeAcme(t)
	want := GroupFile{
		Schema: GroupsSchema, Owner: "acme", Generation: 4, Base: 3,
		Rules: []FileRule{
			{Verbs: []Verb{Mail, Prompt}, From: "ops", To: "dev"},
			{Verbs: []Verb{Status, Heartbeat}, From: "*", To: "*"},
		},
		Exceptions: []FileException{{From: "acme.ops.alice", To: "acme.dev.erin", Effect: ExceptionAllow}},
	}
	if !reflect.DeepEqual(g, want) {
		t.Fatalf("decoded %+v\nwant %+v", g, want)
	}
}

func TestDecodeGroupsStrict(t *testing.T) {
	for name, in := range map[string]string{
		"unknown field":         `{"schema":"mash.groups/1","owner":"acme","rulez":[]}`,
		"unknown rule field":    `{"schema":"mash.groups/1","owner":"acme","rules":[{"verbs":["mail"],"from":"a","to":"b","why":"x"}]}`,
		"unknown exception key": `{"schema":"mash.groups/1","owner":"acme","exceptions":[{"from":"a","to":"b","effect":"allow","x":1}]}`,
		"wrong schema":          `{"schema":"mash.groups/2","owner":"acme"}`,
		"no schema":             `{"owner":"acme"}`,
		"trailing data":         `{"schema":"mash.groups/1","owner":"acme"} {}`,
		"not json":              `owner: acme`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeGroups([]byte(in)); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

// The acme story: ops may mail and prompt dev; ops has alice and bob, dev has carol and dave; status and heartbeat are open.
func TestLowerAcmeGolden(t *testing.T) {
	g := acmeFile()
	ls, err := Lower(g, acmeEndpoints)
	if err != nil {
		t.Fatal(err)
	}
	want := ListSet{
		Owner: "acme", Base: 3,
		Switches: append(switches("acme.dev", Closed, Closed, Closed, Closed), switches("acme.ops", Closed, Closed, Closed, Closed)...),
		Senders: []SenderLists{
			{Sender: "acme.dev.carol"}, {Sender: "acme.dev.dave"},
			{Sender: "acme.ops.alice"}, {Sender: "acme.ops.bob"},
		},
		Rules: []GroupRule{
			{From: "acme.dev", To: "*", Verbs: []Verb{Status, Heartbeat}, Effect: Allow},
			{From: "acme.ops", To: "*", Verbs: []Verb{Status, Heartbeat}, Effect: Allow},
			{From: "acme.ops", To: "acme.dev", Verbs: []Verb{Mail, Prompt}, Effect: Allow},
		},
	}
	if !reflect.DeepEqual(ls, want) {
		t.Fatalf("lowered\n%+v\nwant\n%+v", ls, want)
	}
	// Endpoint order and file rule order do not change the result.
	rev := slices.Clone(acmeEndpoints)
	slices.Reverse(rev)
	g.Rules = []FileRule{g.Rules[1], g.Rules[0]}
	ls2, err := Lower(g, rev)
	if err != nil || !reflect.DeepEqual(ls2, want) {
		t.Fatalf("order changed the result: %v\n%+v", err, ls2)
	}
}

func TestLowerAcmeCompilesAndChecks(t *testing.T) {
	ls, c := lowerCompile(t, decodeAcme(t))
	if err := Check(ls, c); err != nil {
		t.Fatal(err)
	}
	var ops Template
	for _, tp := range c.Templates {
		if tp.Group == "acme.ops" {
			ops = tp
		}
	}
	for _, l := range []string{"agents.mail.acme.dev.*", "agents.prompt.acme.dev.*", "agents.status.acme.*.*"} {
		if !slices.Contains(ops.Permissions.Pub.Allow, l) {
			t.Errorf("ops template has no publish line %q: %v", l, ops.Permissions.Pub.Allow)
		}
	}
	if !slices.Contains(ops.Permissions.Sub.Allow, "agents.hb.acme.*.*") {
		t.Errorf("ops template has no heartbeat subscribe line: %v", ops.Permissions.Sub.Allow)
	}
	if slices.Contains(ops.Permissions.Pub.Allow, "agents.mail.acme.ops.*") {
		t.Error("ops can mail its own group: the owner line must stay off")
	}

	named := []string{"acme.ops.alice", "acme.ops.bob", "acme.dev.carol", "acme.dev.dave", "acme.dev.erin"}
	r := reachOfT(t, c, "acme.ops.alice", named)
	for _, v := range []Verb{Mail, Prompt} {
		if !slices.Equal(r[v], []string{"acme.dev.carol", "acme.dev.dave", "acme.dev.erin"}) {
			t.Errorf("alice %s reach: %v", v, r[v])
		}
	}
	for _, v := range []Verb{Status, Heartbeat} {
		if len(r[v]) != len(named) {
			t.Errorf("alice %s reach: %v", v, r[v])
		}
	}
	// dev has no rule: mail and prompt stay closed to everyone, its own group included.
	r = reachOfT(t, c, "acme.dev.carol", named)
	if len(r[Mail]) != 0 || len(r[Prompt]) != 0 {
		t.Errorf("carol reaches mail %v prompt %v with no rule", r[Mail], r[Prompt])
	}
	if len(r[Status]) != len(named) || len(r[Heartbeat]) != len(named) {
		t.Errorf("carol status %v heartbeat %v: want all open", r[Status], r[Heartbeat])
	}
}

// A group with an endpoint and no rule: mail and prompt closed everywhere, status and heartbeat open.
func TestGroupWithEndpointAndNoRule(t *testing.T) {
	g := GroupFile{Schema: GroupsSchema, Owner: "acme"}
	ls, err := Lower(g, []string{"acme.qa.zed", "acme.qa.yan"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	named := []string{"acme.qa.zed", "acme.qa.yan"}
	r := reachOfT(t, c, "acme.qa.zed", named)
	if len(r[Mail]) != 0 || len(r[Prompt]) != 0 {
		t.Fatalf("mail %v prompt %v: want closed", r[Mail], r[Prompt])
	}
	if len(r[Status]) != 2 || len(r[Heartbeat]) != 2 {
		t.Fatalf("status %v heartbeat %v: want open", r[Status], r[Heartbeat])
	}
	e, err := Explain(ls, c, "acme.qa.zed", "acme.qa.yan")
	if err != nil {
		t.Fatal(err)
	}
	if e.Verbs[0].Allowed || e.Verbs[0].Reason != ReasonNoEntry {
		t.Errorf("mail: %+v", e.Verbs[0])
	}
	if !e.Verbs[2].Allowed || e.Verbs[2].Reason != ReasonRule || !strings.Contains(e.Verbs[2].Detail, `rule "acme.qa" to "*" allows status`) {
		t.Errorf("status: %+v", e.Verbs[2])
	}
}

func TestExceptionAllowAndDeny(t *testing.T) {
	g := acmeFile()
	g.Exceptions = []FileException{
		{From: "acme.ops.alice", To: "acme.dev.erin", Effect: ExceptionAllow},
		{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny},
		{From: "acme.ops.bob", To: "acme.dev.dave", Effect: ExceptionDeny},
	}
	ls, c := lowerCompile(t, g)
	var alice, bob SenderLists
	for _, s := range ls.Senders {
		switch s.Sender {
		case "acme.ops.alice":
			alice = s
		case "acme.ops.bob":
			bob = s
		}
	}
	if !slices.Equal(alice.Allow, []string{"acme.dev.erin"}) || !slices.Equal(alice.Deny, []string{"acme.dev.carol"}) {
		t.Fatalf("alice lists: %+v", alice)
	}
	if len(bob.Allow) != 0 || !slices.Equal(bob.Deny, []string{"acme.dev.dave"}) {
		t.Fatalf("bob lists: %+v", bob)
	}
	named := []string{"acme.dev.carol", "acme.dev.dave", "acme.dev.erin"}
	r := reachOfT(t, c, "acme.ops.alice", named)
	if !slices.Equal(r[Mail], []string{"acme.dev.dave", "acme.dev.erin"}) {
		t.Errorf("alice mail: %v", r[Mail])
	}
	// A deny covers mail and prompt only: status and heartbeat of the pair stay open.
	if slices.Contains(r[Mail], "acme.dev.carol") || slices.Contains(r[Prompt], "acme.dev.carol") {
		t.Errorf("alice still reaches carol with mail or prompt: %v %v", r[Mail], r[Prompt])
	}
	if !slices.Contains(r[Status], "acme.dev.carol") || !slices.Contains(r[Heartbeat], "acme.dev.carol") {
		t.Errorf("deny closed status or heartbeat to carol: %v %v", r[Status], r[Heartbeat])
	}
	r = reachOfT(t, c, "acme.ops.bob", named)
	if !slices.Equal(r[Mail], []string{"acme.dev.carol", "acme.dev.erin"}) {
		t.Errorf("bob mail: %v", r[Mail])
	}

	e, err := Explain(ls, c, "acme.ops.alice", "acme.dev.carol")
	if err != nil {
		t.Fatal(err)
	}
	if e.Verbs[0].Allowed || e.Verbs[0].Reason != ReasonDenyTag || !strings.Contains(e.Verbs[0].Detail, "exception") {
		t.Errorf("deny: %+v", e.Verbs[0])
	}
	e, err = Explain(ls, c, "acme.ops.alice", "acme.dev.erin")
	if err != nil {
		t.Fatal(err)
	}
	if !e.Verbs[0].Allowed || e.Verbs[0].Reason != ReasonAllowTag {
		t.Errorf("allow: %+v", e.Verbs[0])
	}
	e, err = Explain(ls, c, "acme.ops.alice", "acme.dev.dave")
	if err != nil {
		t.Fatal(err)
	}
	if !e.Verbs[0].Allowed || e.Verbs[0].Reason != ReasonRule || !strings.Contains(e.Verbs[0].Detail, `rule "acme.ops" to "acme.dev" allows mail`) {
		t.Errorf("rule: %+v", e.Verbs[0])
	}
}

// An allow and a deny of one pair under Lower: deny wins, the allow is dropped and a note says so. Shape A's validator
// still refuses a hand-written sender with both.
func TestExceptionAllowAndDenySamePairDenyWins(t *testing.T) {
	g := acmeFile()
	g.Exceptions = []FileException{
		{From: "acme.ops.bob", To: "acme.dev.dave", Effect: ExceptionAllow},
		{From: "acme.ops.bob", To: "acme.dev.dave", Effect: ExceptionDeny},
	}
	ls, notes, err := LowerWithNotes(g, acmeEndpoints)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	var bob SenderLists
	for _, s := range ls.Senders {
		if s.Sender == "acme.ops.bob" {
			bob = s
		}
	}
	if len(bob.Allow) != 0 || !slices.Equal(bob.Deny, []string{"acme.dev.dave"}) {
		t.Fatalf("want the deny only: %+v", bob)
	}
	if !hasNote(notes, "exception 1", "deny wins") {
		t.Errorf("no deny-wins note: %+v", notes)
	}
	if _, err := Compile(ls); err != nil {
		t.Errorf("Compile: %v", err)
	}
	// A hand-written set with both is still refused.
	bob.Allow = []string{"acme.dev.dave"}
	for i := range ls.Senders {
		if ls.Senders[i].Sender == "acme.ops.bob" {
			ls.Senders[i] = bob
		}
	}
	if err := Validate(ls); err == nil || !strings.Contains(err.Error(), "also on the allow list; an address is allowed or denied, not both") {
		t.Errorf("Validate: %v", err)
	}
	if err := Check(ls, &Compiled{Owner: "acme"}); err == nil || !strings.Contains(err.Error(), "also on the allow list") {
		t.Errorf("Check: %v", err)
	}
}

// A deny of an address no rule reaches takes nothing away: refused with the validator's reason.
func TestExceptionDenyOutsideEveryRule(t *testing.T) {
	g := acmeFile()
	g.Rules = g.Rules[:1] // no status or heartbeat statement, but they are open by default; close them
	g.Rules = append(g.Rules, FileRule{Verbs: []Verb{Status, Heartbeat}, From: "*", To: "*", Effect: Close})
	g.Exceptions = []FileException{{From: "acme.dev.carol", To: "acme.ops.alice", Effect: ExceptionDeny}}
	if _, err := Lower(g, acmeEndpoints); err == nil {
		t.Fatal("want refusal")
	}
}

func TestWildcardsRefused(t *testing.T) {
	// In an exception (shape C).
	for _, to := range []string{"acme.dev.*", "acme.*.erin", "acme.dev.>", "*"} {
		g := acmeFile()
		g.Exceptions = []FileException{{From: "acme.ops.alice", To: to, Effect: ExceptionAllow}}
		_, err := Lower(g, acmeEndpoints)
		var ve *ValidationError
		if !errors.As(err, &ve) {
			t.Fatalf("to %q: want *ValidationError, got %v", to, err)
		}
	}
	g := acmeFile()
	g.Exceptions = []FileException{{From: "acme.ops.*", To: "acme.dev.erin", Effect: ExceptionAllow}}
	if _, err := Lower(g, acmeEndpoints); err == nil {
		t.Error("wildcard exception from accepted")
	}
	// In a rule group other than the lone "*".
	for _, bad := range []string{"d*", "*.dev", "dev.*", ">"} {
		g := acmeFile()
		g.Rules = []FileRule{{Verbs: []Verb{Mail}, From: "ops", To: bad}}
		if _, err := Lower(g, acmeEndpoints); err == nil {
			t.Errorf("rule to %q accepted", bad)
		}
		g.Rules = []FileRule{{Verbs: []Verb{Mail}, From: bad, To: "dev"}}
		if bad != "*" {
			if _, err := Lower(g, acmeEndpoints); err == nil {
				t.Errorf("rule from %q accepted", bad)
			}
		}
	}
	// In a name and an allow entry (shape A), with rules present.
	ls, _ := lowerCompile(t, acmeFile())
	for name, mut := range map[string]func(*ListSet){
		"allow entry": func(l *ListSet) { l.Senders[0].Allow = []string{"acme.dev.*"} },
		"deny entry":  func(l *ListSet) { l.Senders[2].Deny = []string{"acme.dev.*"} },
		"sender name": func(l *ListSet) { l.Senders = append(l.Senders, SenderLists{Sender: "acme.dev.*"}) },
		"rule from":   func(l *ListSet) { l.Rules[0].From = "*" },
		"rule to":     func(l *ListSet) { l.Rules[2].To = "acme.*" },
	} {
		t.Run(name, func(t *testing.T) {
			x := cloneListSet(ls)
			mut(&x)
			if err := Validate(x); err == nil {
				t.Fatal("want refusal")
			}
		})
	}
}

// A wildcard tag on a compiled user is refused unless the line it makes is one a rule generates.
func TestWildcardTagRefused(t *testing.T) {
	ls, c := lowerCompile(t, acmeFile())
	for _, tc := range []struct {
		sender, tag string
		refused     bool
	}{
		{"acme.dev.carol", "allow:ops.*", true},     // dev has no rule to ops
		{"acme.dev.carol", "allow:*.*", true},       // mail to every group
		{"acme.ops.alice", "allow:*.*", true},       // the mail line agents.mail.acme.*.* is no rule's line
		{"acme.ops.alice", "allow:dev.*", false},    // mail and prompt lines are the rule's own; no status line exists to widen
		{"acme.ops.alice", "allow:ops.*", true},     // ops has no rule to ops
		{"acme.ops.alice", "allow:ops.bob", true},   // an exact allow no list gives
		{"acme.ops.alice", "allow:dev.erin", false}, // an exact address a rule already gives: nothing is added
	} {
		x := cloneCompiled(c)
		for i := range x.Users {
			if x.Users[i].Sender == tc.sender {
				x.Users[i].Tags = append(x.Users[i].Tags, tc.tag)
			}
		}
		err := Check(ls, x)
		if tc.refused && err == nil {
			t.Errorf("%s with tag %q: Check accepted it", tc.sender, tc.tag)
		}
		if !tc.refused && err != nil {
			t.Errorf("%s with tag %q: %v", tc.sender, tc.tag, err)
		}
	}
}

// A wildcard line that no rule generates is refused, and so is a rule line in a group with no such rule.
func TestWildcardLineRefused(t *testing.T) {
	ls, c := lowerCompile(t, acmeFile())
	for name, line := range map[string]string{
		"owner line not shared": "agents.mail.acme.ops.*",
		"all groups mail":       "agents.mail.acme.*.*",
		"other group prompt":    "agents.prompt.acme.qa.*",
	} {
		t.Run(name, func(t *testing.T) {
			x := cloneCompiled(c)
			for i := range x.Templates {
				if x.Templates[i].Group == "acme.ops" {
					x.Templates[i].Permissions.Pub.Allow = append(slices.Clone(x.Templates[i].Permissions.Pub.Allow), line)
				}
			}
			if err := Check(ls, x); err == nil {
				t.Fatal("Check accepted the line")
			}
		})
	}
	// dev has no mail rule: the line ops gets is refused in dev's template.
	x := cloneCompiled(c)
	for i := range x.Templates {
		if x.Templates[i].Group == "acme.dev" {
			x.Templates[i].Permissions.Pub.Allow = append(slices.Clone(x.Templates[i].Permissions.Pub.Allow), "agents.mail.acme.dev.*")
		}
	}
	if err := Check(ls, x); err == nil {
		t.Fatal("dev template with ops's rule line accepted")
	}
}

func TestCloseHeartbeatRule(t *testing.T) {
	g := acmeFile()
	g.Rules = []FileRule{
		{Verbs: []Verb{Mail, Prompt}, From: "ops", To: "dev"},
		{Verbs: []Verb{Heartbeat}, From: "ops", To: "dev", Effect: Close},
	}
	ls, c := lowerCompile(t, g)
	var ops Template
	for _, tp := range c.Templates {
		if tp.Group == "acme.ops" {
			ops = tp
		}
	}
	if !slices.Contains(ops.Permissions.Sub.Allow, "agents.hb.acme.ops.*") {
		t.Errorf("ops lost its own group's heartbeat: %v", ops.Permissions.Sub.Allow)
	}
	for _, l := range ops.Permissions.Sub.Allow {
		if l == "agents.hb.acme.*.*" || l == "agents.hb.acme.dev.*" {
			t.Errorf("ops template keeps heartbeat line %q after the close", l)
		}
	}
	if !slices.Contains(ops.Permissions.Pub.Allow, "agents.status.acme.*.*") {
		t.Errorf("close of heartbeat took status away: %v", ops.Permissions.Pub.Allow)
	}
	named := []string{"acme.ops.alice", "acme.ops.bob", "acme.dev.carol"}
	r := reachOfT(t, c, "acme.ops.alice", named)
	if !slices.Equal(r[Heartbeat], []string{"acme.ops.alice", "acme.ops.bob"}) {
		t.Errorf("alice heartbeat: %v", r[Heartbeat])
	}
	if len(r[Status]) != 3 {
		t.Errorf("alice status: %v", r[Status])
	}
	// dev has no close: it still watches ops.
	if r := reachOfT(t, c, "acme.dev.carol", named); len(r[Heartbeat]) != 3 {
		t.Errorf("carol heartbeat: %v", r[Heartbeat])
	}
	e, err := Explain(ls, c, "acme.ops.alice", "acme.dev.carol")
	if err != nil {
		t.Fatal(err)
	}
	hb := e.Verbs[3]
	if hb.Allowed || !strings.Contains(hb.Detail, `rule "acme.ops" to "acme.dev" closes heartbeat`) {
		t.Errorf("heartbeat explanation: %+v", hb)
	}

	// Close to "*" removes every heartbeat line of the group: no subscribe line is left but the tag's.
	g.Rules[1].To = "*"
	_, c = lowerCompile(t, g)
	for _, tp := range c.Templates {
		if tp.Group != "acme.ops" {
			continue
		}
		for _, l := range tp.Permissions.Sub.Allow {
			if strings.HasPrefix(l, "agents.hb.acme.") && !strings.Contains(l, "{{") {
				t.Errorf("heartbeat line %q after close to *", l)
			}
		}
	}
}

func TestCloseRuleRefusedForMailAndPrompt(t *testing.T) {
	for _, v := range []Verb{Mail, Prompt} {
		g := acmeFile()
		g.Rules = append(g.Rules, FileRule{Verbs: []Verb{v}, From: "ops", To: "dev", Effect: Close})
		_, err := Lower(g, acmeEndpoints)
		if err == nil || !strings.Contains(err.Error(), "close is legal only for status and heartbeat") {
			t.Errorf("%s: %v", v, err)
		}
	}
	// And in the list set itself.
	ls, _ := lowerCompile(t, acmeFile())
	ls.Rules = append(ls.Rules, GroupRule{From: "acme.dev", To: "acme.ops", Verbs: []Verb{Mail}, Effect: Close})
	if err := Validate(ls); err == nil {
		t.Error("close of mail accepted by Validate")
	}
}

// An exception has no verb field: a "verb" key is an unknown field, refused like any other.
func TestExceptionVerbKeyRefused(t *testing.T) {
	for name, key := range map[string]string{
		"list":  `"verbs":["mail","prompt"]`,
		"empty": `"verbs":[]`,
		"all":   `"verbs":["mail","prompt","status","heartbeat"]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeGroups([]byte(`{"schema":"mash.groups/1","owner":"acme","exceptions":[{` + key + `,"from":"acme.ops.alice","to":"acme.dev.erin","effect":"allow"}]}`))
			if err == nil || !strings.Contains(err.Error(), "unknown field") || !strings.Contains(err.Error(), "verb") {
				t.Errorf("want the unknown-field refusal naming verb, got %v", err)
			}
		})
	}
	// Missing effect.
	g := acmeFile()
	g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.erin"}}
	if _, err := Lower(g, acmeEndpoints); err == nil || !strings.Contains(err.Error(), "effect") {
		t.Errorf("missing effect: %v", err)
	}
}

// An allow exception covers mail and prompt only. It neither opens a heartbeat that a close rule closes (and so is no
// longer refused), nor changes status or heartbeat reach for its pair.
func TestExceptionAllowMailPromptOnly(t *testing.T) {
	// No rule gives ops mail or prompt to qa; the close rule takes heartbeat from ops to qa.
	endpoints := append(slices.Clone(acmeEndpoints), "acme.qa.zed")
	g := acmeFile()
	g.Rules = append(g.Rules[:1], FileRule{Verbs: []Verb{Heartbeat}, From: "ops", To: "qa", Effect: Close})
	g.Exceptions = []FileException{
		{From: "acme.ops.alice", To: "acme.qa.zed", Effect: ExceptionAllow},
		{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny},
	}
	ls, err := Lower(g, endpoints)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	c, err := Compile(ls)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	named := []string{"acme.dev.carol", "acme.qa.zed"}
	r := reachOfT(t, c, "acme.ops.alice", named)
	if !slices.Equal(r[Mail], []string{"acme.qa.zed"}) || !slices.Equal(r[Prompt], []string{"acme.qa.zed"}) {
		t.Errorf("alice mail %v prompt %v: want zed only (allow gives zed, deny removes carol)", r[Mail], r[Prompt])
	}
	// Status is open to every group; heartbeat is closed ops to qa and stays closed: the allow does not open it.
	if !slices.Equal(r[Status], []string{"acme.dev.carol", "acme.qa.zed"}) {
		t.Errorf("alice status %v: want carol and zed, the exceptions do not touch it", r[Status])
	}
	if !slices.Equal(r[Heartbeat], []string{"acme.dev.carol"}) {
		t.Errorf("alice heartbeat %v: want carol only; the close rule holds and the deny does not remove carol", r[Heartbeat])
	}
}

func TestLowerRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		mut       func(*GroupFile)
		endpoints []string
		want      string
	}{
		"other owner endpoint": {func(*GroupFile) {}, []string{"zed.ops.alice"}, "owner"},
		"wildcard endpoint":    {func(*GroupFile) {}, []string{"acme.ops.*"}, "wildcard"},
		"endpoint twice":       {func(*GroupFile) {}, []string{"acme.ops.alice", "acme.ops.alice"}, "twice"},
		"owner in a group":     {func(g *GroupFile) { g.Rules[0].To = "acme.dev" }, acmeEndpoints, "bare name"},
		"no verbs":             {func(g *GroupFile) { g.Rules[0].Verbs = nil }, acmeEndpoints, "no verbs"},
		"unknown effect":       {func(g *GroupFile) { g.Rules[0].Effect = "deny" }, acmeEndpoints, "unknown effect"},
		"exception sender unknown": {func(g *GroupFile) {
			g.Exceptions = []FileException{{From: "acme.ops.zoe", To: "acme.dev.erin", Effect: ExceptionAllow}}
		}, acmeEndpoints, "not an endpoint"},
		"exception other owner": {func(g *GroupFile) {
			g.Exceptions = []FileException{{From: "acme.ops.alice", To: "zed.dev.erin", Effect: ExceptionAllow}}
		}, acmeEndpoints, "owner"},
	} {
		t.Run(name, func(t *testing.T) {
			g := acmeFile()
			tc.mut(&g)
			_, err := Lower(g, tc.endpoints)
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("want *ValidationError, got %T %v", err, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want %q in %v", tc.want, err)
			}
		})
	}
}

func TestValidateRules(t *testing.T) {
	base := func() ListSet {
		ls, _ := Lower(acmeFile(), acmeEndpoints)
		return ls
	}
	for name, tc := range map[string]struct {
		mut  func(*ListSet)
		want string
	}{
		"to star ok then dup": {func(l *ListSet) { l.Rules = append(l.Rules, l.Rules[0]) }, "twice"},
		"other owner from":    {func(l *ListSet) { l.Rules[0].From = "zed.dev" }, "owner"},
		"other owner to":      {func(l *ListSet) { l.Rules[2].To = "zed.dev" }, "owner"},
		"three-part to":       {func(l *ListSet) { l.Rules[2].To = "acme.dev.carol" }, "single sender"},
		"unknown verb":        {func(l *ListSet) { l.Rules[2].Verbs = []Verb{"post"} }, "unknown verb"},
		"unknown effect":      {func(l *ListSet) { l.Rules[2].Effect = "deny" }, "unknown effect"},
		"no verbs":            {func(l *ListSet) { l.Rules[2].Verbs = nil }, "no verbs"},
	} {
		t.Run(name, func(t *testing.T) {
			ls := base()
			tc.mut(&ls)
			err := Validate(ls)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
	// An empty effect is allow, and "*" as To is legal.
	ls := base()
	ls.Rules[2].Effect = ""
	if err := Validate(ls); err != nil {
		t.Fatal(err)
	}
}

func TestShowReportsRules(t *testing.T) {
	ls, c := lowerCompile(t, acmeFile())
	v, err := Show(ls, c, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Rules) != 6 { // ops: status, heartbeat to *, mail, prompt to dev; dev: status, heartbeat to *
		t.Fatalf("rules: %+v", v.Rules)
	}
	if v.Rules[0] != (RuleView{"acme.dev", "*", Status, Allow}) {
		t.Errorf("first rule: %+v", v.Rules[0])
	}
	for _, s := range v.Senders {
		if s.Sender != "acme.ops.alice" {
			continue
		}
		if !slices.Equal(s.Reach[0].Receivers, []string{"acme.dev.carol", "acme.dev.dave"}) {
			t.Errorf("alice mail reach: %v", s.Reach[0].Receivers)
		}
	}
}

func TestDryRunTreatsRuleLikeOtherLines(t *testing.T) {
	old, _ := lowerCompile(t, acmeFile())

	// Dropping the mail and prompt rule changes the ops template only: the group disconnects, no tag changes.
	g := acmeFile()
	g.Rules = g.Rules[1:]
	next, _ := lowerCompile(t, g)
	p := DryRun(&old, next, nil)
	if p.Refused {
		t.Fatalf("refused: %+v", p.Refusals)
	}
	if len(p.Templates) != 1 || p.Templates[0].Group != "acme.ops" || p.Templates[0].Change != TemplateChanged || !p.Templates[0].Disconnects {
		t.Errorf("templates: %+v", p.Templates)
	}
	if len(p.Tags) != 0 || len(p.RotateAndRevoke) != 0 {
		t.Errorf("tags %+v rotate %v", p.Tags, p.RotateAndRevoke)
	}
	var removed []string
	for _, rc := range p.Receivers {
		if rc.Sender == "acme.ops.alice" && rc.Verb == Mail {
			removed = rc.Removed
		}
	}
	if !slices.Equal(removed, []string{"acme.dev.carol", "acme.dev.dave"}) {
		t.Errorf("alice mail removed: %v (%+v)", removed, p.Receivers)
	}

	// A deny exception narrows: its sender rotates and the old credential is revoked.
	g = acmeFile()
	g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny}}
	next, _ = lowerCompile(t, g)
	p = DryRun(&old, next, nil)
	if p.Refused || !slices.Equal(p.RotateAndRevoke, []string{"acme.ops.alice"}) {
		t.Errorf("refused %v rotate %v: %+v", p.Refused, p.RotateAndRevoke, p.Refusals)
	}
	if !Narrowed(nil, []string{"deny:dev.carol"}) {
		t.Error("Narrowed does not see the deny tag")
	}

	// An allow exception widens only.
	g = acmeFile()
	g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.erin", Effect: ExceptionAllow}}
	next, _ = lowerCompile(t, g)
	p = DryRun(&old, next, nil)
	if p.Refused || len(p.RotateAndRevoke) != 0 || !slices.Equal(p.NewCredential, []string{"acme.ops.alice"}) {
		t.Errorf("refused %v rotate %v new %v", p.Refused, p.RotateAndRevoke, p.NewCredential)
	}

	// A bad rule is a validate refusal in the plan.
	bad := cloneListSet(old)
	bad.Rules[2].To = "acme.*"
	p = DryRun(&old, bad, nil)
	if !p.Refused || p.Refusals[0].Stage != StageValidate {
		t.Errorf("plan: %+v", p)
	}
}

func TestDigestCoversRules(t *testing.T) {
	a, _ := lowerCompile(t, acmeFile())
	b := cloneListSet(a)
	if DigestListSet(a) != DigestListSet(b) {
		t.Fatal("equal list sets digest differently")
	}
	b.Rules = b.Rules[1:]
	if DigestListSet(a) == DigestListSet(b) {
		t.Fatal("dropping a rule leaves the digest unchanged")
	}
	// A list set without rules digests as it did before rules existed: the rules section is absent, not empty.
	b.Rules = nil
	c := cloneListSet(b)
	c.Rules = []GroupRule{}
	if DigestListSet(b) != DigestListSet(c) {
		t.Fatal("nil and empty rules digest differently")
	}
}

func cloneListSet(ls ListSet) ListSet {
	out := ls
	out.Switches = slices.Clone(ls.Switches)
	out.Senders = make([]SenderLists, len(ls.Senders))
	for i, s := range ls.Senders {
		out.Senders[i] = SenderLists{s.Sender, slices.Clone(s.Allow), slices.Clone(s.Deny)}
	}
	out.Rules = make([]GroupRule, len(ls.Rules))
	for i, r := range ls.Rules {
		r.Verbs = slices.Clone(r.Verbs)
		out.Rules[i] = r
	}
	return out
}

func cloneCompiled(c *Compiled) *Compiled {
	out := &Compiled{Owner: c.Owner}
	for _, t := range c.Templates {
		out.Templates = append(out.Templates, Template{Group: t.Group, Permissions: t.Permissions})
	}
	for _, u := range c.Users {
		u.Tags = slices.Clone(u.Tags)
		out.Users = append(out.Users, u)
	}
	return out
}

// A rule's verbs key is "verbs" (contract REQ-002); the singular "verb" is an unknown field, refused as such.
func TestDecodeGroupsRuleVerbsKey(t *testing.T) {
	if _, err := DecodeGroups([]byte(`{"schema":"mash.groups/1","owner":"acme","rules":[{"verbs":["mail"],"from":"ops","to":"dev"}]}`)); err != nil {
		t.Fatalf(`"verbs" refused: %v`, err)
	}
	_, err := DecodeGroups([]byte(`{"schema":"mash.groups/1","owner":"acme","rules":[{"verb":["mail"],"from":"ops","to":"dev"}]}`))
	if err == nil || !strings.Contains(err.Error(), "unknown field") || !strings.Contains(err.Error(), "verb") {
		t.Fatalf(`"verb" not refused as an unknown field: %v`, err)
	}
}
