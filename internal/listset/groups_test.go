package listset

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const acmeJSON = `{"schema":"mash.groups/1","owner":"acme",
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
		Schema: GroupsSchema, Owner: "acme",
		Rules: []FileRule{
			{Verbs: []Verb{Mail, Prompt}, From: "ops", To: "dev"},
			{Verbs: []Verb{Status, Heartbeat}, From: "*", To: "*"},
		},
	}
}

func lowerCompile(t *testing.T, g GroupFile) (ListSet, *Compiled) {
	t.Helper()
	return lowerCompile2(t, g, acmeEndpoints)
}

func lowerCompile2(t *testing.T, g GroupFile, endpoints []string) (ListSet, *Compiled) {
	t.Helper()
	ls, err := Lower(g, endpoints)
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
		Schema: GroupsSchema, Owner: "acme",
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
		"generation key":        `{"schema":"mash.groups/1","owner":"acme","generation":4}`,
		"base_generation key":   `{"schema":"mash.groups/1","owner":"acme","base_generation":3}`,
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
		Owner:    "acme",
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
	ops := templateOf(c, "acme.ops")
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
	if e.Verbs[0].Allowed || e.Verbs[0].Reason != ReasonDeny || !strings.Contains(e.Verbs[0].Detail, "exception") {
		t.Errorf("deny: %+v", e.Verbs[0])
	}
	e, err = Explain(ls, c, "acme.ops.alice", "acme.dev.erin")
	if err != nil {
		t.Fatal(err)
	}
	if !e.Verbs[0].Allowed || e.Verbs[0].Reason != ReasonAllow {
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

// A deny exception on a pair that a deny rule already denies, or that nothing opens, is no mistake (REQ-006): it lowers,
// and the notes say it changes nothing.
func TestExceptionDenyOfADeniedPairIsANote(t *testing.T) {
	g := acmeFile()
	g.Rules = g.Rules[:1]
	g.Rules = append(g.Rules, FileRule{Verbs: []Verb{Mail, Prompt, Status, Heartbeat}, From: "dev", To: "ops", Effect: Deny})
	g.Exceptions = []FileException{{From: "acme.dev.carol", To: "acme.ops.alice", Effect: ExceptionDeny}}
	_, notes, err := LowerWithNotes(g, acmeEndpoints)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if !hasNote(notes, "exception 1", "a deny rule already denies this pair") {
		t.Errorf("no already-denied note: %+v", notes)
	}
	for _, n := range notes {
		if strings.HasPrefix(n.Entry, "exception 1") && n.Level != LevelInfo {
			t.Errorf("note %+v is not info", n)
		}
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

// A wildcard line on a compiled endpoint is refused unless it is a line a rule generates.
func TestWildcardLineOnEndpointRefused(t *testing.T) {
	ls, c := lowerCompile(t, acmeFile())
	for _, tc := range []struct {
		sender, line string
		refused      bool
	}{
		{"acme.dev.carol", "agents.mail.acme.ops.*", true},     // dev has no rule to ops
		{"acme.dev.carol", "agents.mail.acme.*.*", true},       // mail to every group
		{"acme.ops.alice", "agents.mail.acme.*.*", true},       // the mail line agents.mail.acme.*.* is no rule's line
		{"acme.ops.alice", "agents.mail.acme.dev.*", false},    // the rule's own line
		{"acme.ops.alice", "agents.mail.acme.ops.*", true},     // ops has no rule to ops
		{"acme.ops.alice", "agents.mail.acme.ops.bob", true},   // an exact allow no list gives
		{"acme.ops.alice", "agents.mail.acme.dev.erin", false}, // an exact address a rule already gives: nothing is added
	} {
		x := cloneCompiled(c)
		e := endpointOf(x, tc.sender)
		e.Permissions.Pub.Allow = append(e.Permissions.Pub.Allow, tc.line)
		err := Check(ls, x)
		if tc.refused && err == nil {
			t.Errorf("%s with line %q: Check accepted it", tc.sender, tc.line)
		}
		if !tc.refused && err != nil {
			t.Errorf("%s with line %q: %v", tc.sender, tc.line, err)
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
			for i := range x.Endpoints {
				if strings.HasPrefix(x.Endpoints[i].Sender, "acme.ops.") {
					x.Endpoints[i].Permissions.Pub.Allow = append(slices.Clone(x.Endpoints[i].Permissions.Pub.Allow), line)
				}
			}
			if err := Check(ls, x); err == nil {
				t.Fatal("Check accepted the line")
			}
		})
	}
	// dev has no mail rule: the line ops gets is refused in dev's template.
	x := cloneCompiled(c)
	for i := range x.Endpoints {
		if strings.HasPrefix(x.Endpoints[i].Sender, "acme.dev.") {
			x.Endpoints[i].Permissions.Pub.Allow = append(slices.Clone(x.Endpoints[i].Permissions.Pub.Allow), "agents.mail.acme.dev.*")
		}
	}
	if err := Check(ls, x); err == nil {
		t.Fatal("dev template with ops's rule line accepted")
	}
}

func TestDenyHeartbeatRule(t *testing.T) {
	g := acmeFile()
	g.Rules = []FileRule{
		{Verbs: []Verb{Mail, Prompt}, From: "ops", To: "dev"},
		{Verbs: []Verb{Heartbeat}, From: "ops", To: "dev", Effect: Deny},
	}
	ls, c := lowerCompile(t, g)
	ops := templateOf(c, "acme.ops")
	if !slices.Contains(ops.Permissions.Sub.Allow, "agents.hb.acme.*.*") {
		t.Errorf("ops lost the owner-wide heartbeat line: %v", ops.Permissions.Sub.Allow)
	}
	if !slices.Equal(ops.Permissions.Sub.Deny, []string{"agents.hb.acme.dev.*"}) {
		t.Errorf("ops sub deny %v: want the heartbeat deny of dev", ops.Permissions.Sub.Deny)
	}
	if !slices.Contains(ops.Permissions.Pub.Allow, "agents.status.acme.*.*") || len(ops.Permissions.Pub.Deny) != 0 {
		t.Errorf("deny of heartbeat touched status: allow %v deny %v", ops.Permissions.Pub.Allow, ops.Permissions.Pub.Deny)
	}
	named := []string{"acme.ops.alice", "acme.ops.bob", "acme.dev.carol"}
	r := reachOfT(t, c, "acme.ops.alice", named)
	if !slices.Equal(r[Heartbeat], []string{"acme.ops.alice", "acme.ops.bob"}) {
		t.Errorf("alice heartbeat: %v", r[Heartbeat])
	}
	if len(r[Status]) != 3 {
		t.Errorf("alice status: %v", r[Status])
	}
	// dev has no deny: it still watches ops.
	if r := reachOfT(t, c, "acme.dev.carol", named); len(r[Heartbeat]) != 3 {
		t.Errorf("carol heartbeat: %v", r[Heartbeat])
	}
	e, err := Explain(ls, c, "acme.ops.alice", "acme.dev.carol")
	if err != nil {
		t.Fatal(err)
	}
	hb := e.Verbs[3]
	if hb.Allowed || hb.Reason != ReasonDeny || !strings.Contains(hb.Detail, `rule "acme.ops" to "acme.dev" denies heartbeat`) {
		t.Errorf("heartbeat explanation: %+v", hb)
	}

	// Deny to "*" is the all-groups form: agents.hb.acme.*.*.
	g.Rules[1].To = "*"
	_, c = lowerCompile(t, g)
	for _, tp := range c.Endpoints {
		want := []string(nil)
		if strings.HasPrefix(tp.Sender, "acme.ops.") {
			want = []string{"agents.hb.acme.*.*"}
		}
		if !slices.Equal(tp.Permissions.Sub.Deny, want) {
			t.Errorf("%s sub deny %v, want %v", tp.Sender, tp.Permissions.Sub.Deny, want)
		}
	}
	if r := reachOfT(t, c, "acme.ops.alice", named); len(r[Heartbeat]) != 0 {
		t.Errorf("alice heartbeat after deny to *: %v", r[Heartbeat])
	}
}

// A deny rule is legal on all four verbs and becomes pub deny lines for mail, prompt and status, a sub deny line for
// heartbeat. "close" is no keyword.
func TestDenyRuleAllVerbs(t *testing.T) {
	g := acmeFile()
	g.Rules = []FileRule{
		{Verbs: []Verb{Mail, Prompt}, From: "ops", To: "*"},
		{Verbs: []Verb{Mail, Prompt, Status, Heartbeat}, From: "ops", To: "dev", Effect: Deny},
	}
	ls, c := lowerCompile(t, g)
	a := templateOf(c, "acme.ops").Permissions
	wantPub := []string{"agents.mail.acme.dev.*", "agents.prompt.acme.dev.*", "agents.status.acme.dev.*"}
	for _, l := range wantPub {
		if !slices.Contains(a.Pub.Deny, l) {
			t.Errorf("pub deny %v lacks %q", a.Pub.Deny, l)
		}
	}
	if len(a.Pub.Deny) != 3 || !slices.Equal(a.Sub.Deny, []string{"agents.hb.acme.dev.*"}) {
		t.Errorf("pub deny %v sub deny %v", a.Pub.Deny, a.Sub.Deny)
	}
	if d := templateOf(c, "acme.dev").Permissions; len(d.Pub.Deny) != 0 || len(d.Sub.Deny) != 0 {
		t.Errorf("dev template carries ops's deny lines: %v %v", d.Pub.Deny, d.Sub.Deny)
	}
	r := reachOfT(t, c, "acme.ops.alice", []string{"acme.ops.bob", "acme.dev.carol"})
	for _, v := range Verbs {
		if !slices.Equal(r[v], []string{"acme.ops.bob"}) {
			t.Errorf("alice %s reach %v: want bob only", v, r[v])
		}
	}
	// Validate agrees, and "close" is an unknown effect.
	g.Rules[1].Effect = RuleEffect("close")
	_, err := Lower(g, acmeEndpoints)
	if err == nil || !strings.Contains(err.Error(), `unknown effect "close": use allow or deny`) {
		t.Errorf("Lower: %v", err)
	}
	ls.Rules[len(ls.Rules)-1].Effect = RuleEffect("close")
	if err := Validate(ls); err == nil || !strings.Contains(err.Error(), `unknown effect "close": use allow or deny`) {
		t.Errorf("Validate: %v", err)
	}
}

// Status stays open unless denied, so a group created after lowering is reached: ops denies status to dev, and the
// ops template's owner-wide status line still reaches a group that did not exist when the file was lowered.
func TestDenyStatusReachesLaterGroup(t *testing.T) {
	g := GroupFile{Owner: "acme",
		Rules: []FileRule{
			{Verbs: []Verb{Mail}, From: "ops", To: "dev"},
			{Verbs: []Verb{Status}, From: "ops", To: "dev", Effect: Deny},
		}}
	eps := []string{"acme.ops.alice", "acme.dev.bob", "acme.qa.q"}
	_, c := lowerCompile2(t, g, eps)
	// The template was built before newgrp existed. Its lines are the same after the group is created.
	universe := []string{"acme.ops.alice", "acme.dev.bob", "acme.qa.q", "acme.newgrp.x"}
	r := reachOfT(t, c, "acme.ops.alice", universe)
	if !slices.Equal(r[Status], []string{"acme.newgrp.x", "acme.ops.alice", "acme.qa.q"}) {
		t.Errorf("alice status %v: want qa.q and newgrp.x, not dev.bob", r[Status])
	}
	// The same file lowered again with newgrp present gives ops the same template.
	_, c2 := lowerCompile2(t, g, append(slices.Clone(eps), "acme.newgrp.x"))
	if !reflect.DeepEqual(endpointOf(c, "acme.ops.alice").Permissions, endpointOf(c2, "acme.ops.alice").Permissions) {
		t.Errorf("ops template changed when a group was created:\n%v\n%v", endpointOf(c, "acme.ops.alice").Permissions, endpointOf(c2, "acme.ops.alice").Permissions)
	}
}

// An allow that a deny defeats is a warning that names the deny rule (OP-24).
func TestDefeatedAllowWarning(t *testing.T) {
	g := acmeFile()
	g.Rules = []FileRule{
		{Verbs: []Verb{Mail, Prompt}, From: "ops", To: "*"},
		{Verbs: []Verb{Mail}, From: "ops", To: "dev", Effect: Deny, Note: "dev is frozen"},
		{Verbs: []Verb{Status}, From: "dev", To: "ops"},
	}
	g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionAllow}}
	_, notes, err := LowerWithNotes(g, acmeEndpoints)
	if err != nil {
		t.Fatal(err)
	}
	var got []Note
	for _, n := range notes {
		if strings.Contains(n.Reason, "rule 2") {
			got = append(got, n)
		}
	}
	if len(got) != 2 {
		t.Fatalf("want two warnings (rule 1, exception 1), got %+v", got)
	}
	for _, n := range got {
		if n.Level != LevelWarning || !strings.Contains(n.Reason, "rule 2") {
			t.Errorf("warning %+v does not name the deny rule", n)
		}
	}
	if got[1].Reason != "rule 2 denies mail" {
		t.Errorf("a deny of mail only must say so for an exception that covers mail and prompt: %q", got[1].Reason)
	}
	if !strings.HasPrefix(got[0].Entry, "rule 1") || !strings.HasPrefix(got[1].Entry, "exception 1") || !strings.Contains(got[0].Reason, "mail denied by") {
		t.Errorf("warnings: %+v", got)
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

// An allow exception covers mail and prompt only. It neither opens a heartbeat that a deny rule denies (and so is no
// longer refused), nor changes status or heartbeat reach for its pair.
func TestExceptionAllowMailPromptOnly(t *testing.T) {
	// No rule gives ops mail or prompt to qa; the deny rule takes heartbeat from ops to qa.
	endpoints := append(slices.Clone(acmeEndpoints), "acme.qa.zed")
	g := acmeFile()
	g.Rules = append(g.Rules[:1], FileRule{Verbs: []Verb{Heartbeat}, From: "ops", To: "qa", Effect: Deny})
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
	// Status is open to every group; heartbeat is denied ops to qa and stays denied: the allow does not open it.
	if !slices.Equal(r[Status], []string{"acme.dev.carol", "acme.qa.zed"}) {
		t.Errorf("alice status %v: want carol and zed, the exceptions do not touch it", r[Status])
	}
	if !slices.Equal(r[Heartbeat], []string{"acme.dev.carol"}) {
		t.Errorf("alice heartbeat %v: want carol only; the deny rule holds and the deny does not remove carol", r[Heartbeat])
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
		"unknown effect":       {func(g *GroupFile) { g.Rules[0].Effect = "close" }, acmeEndpoints, "unknown effect"},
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
		"unknown effect":      {func(l *ListSet) { l.Rules[2].Effect = "close" }, "unknown effect"},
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

	// Dropping the mail and prompt rule changes the ops endpoints only: each is a changed template, nothing else.
	g := acmeFile()
	g.Rules = g.Rules[1:]
	next, _ := lowerCompile(t, g)
	p := DryRun(&old, next, nil)
	if p.Refused {
		t.Fatalf("refused: %+v", p.Refusals)
	}
	wantEndpoints(t, p, EndpointChanged, "acme.ops.alice", "acme.ops.bob")
	var removed []string
	for _, rc := range p.Receivers {
		if rc.Sender == "acme.ops.alice" && rc.Verb == Mail {
			removed = rc.Removed
		}
	}
	if !slices.Equal(removed, []string{"acme.dev.carol", "acme.dev.dave"}) {
		t.Errorf("alice mail removed: %v (%+v)", removed, p.Receivers)
	}

	// A deny exception narrows: its sender's template changes, nobody is revoked or issued (REQ-004).
	g = acmeFile()
	g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny}}
	next, _ = lowerCompile(t, g)
	p = DryRun(&old, next, nil)
	if p.Refused {
		t.Fatalf("refused: %+v", p.Refusals)
	}
	wantEndpoints(t, p, EndpointChanged, "acme.ops.alice")

	// An allow exception widens: the same, one changed template.
	g = acmeFile()
	g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.erin", Effect: ExceptionAllow}}
	next, _ = lowerCompile(t, g)
	p = DryRun(&old, next, nil)
	if p.Refused {
		t.Fatalf("refused: %+v", p.Refusals)
	}
	wantEndpoints(t, p, EndpointChanged, "acme.ops.alice")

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

func cloneCompiled(c *Compiled) *Compiled { return cloneEndpoints(c) }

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

// The contract's REQ-002 example file decodes, lowers and compiles; the notes are carried and never compiled.
func TestContractExampleFileWithNotes(t *testing.T) {
	const file = `{
  "schema": "mash.groups/1",
  "owner": "acme",
  "rules": [
    { "verbs": ["mail", "prompt"], "from": "ops", "to": "dev",
      "note": "ops hands work to dev" }
  ],
  "exceptions": [
    { "from": "acme.ops.alice", "to": "acme.dev.carol", "effect": "deny",
      "note": "carol holds payroll data" }
  ]
}`
	g, err := DecodeGroups([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if g.Rules[0].Note != "ops hands work to dev" || g.Exceptions[0].Note != "carol holds payroll data" {
		t.Fatalf("notes not decoded: %+v", g)
	}
	ls, c := lowerCompile(t, g)
	// The same file without notes compiles to the same templates.
	g.Rules[0].Note, g.Exceptions[0].Note = "", ""
	_, c2 := lowerCompile(t, g)
	if !reflect.DeepEqual(c, c2) {
		t.Error("a note changed the compile output")
	}
	_ = ls
	// A message that names the entry prints the note.
	g = decodeAcmeWith(t, file)
	g.Exceptions = append(g.Exceptions, FileException{From: "acme.ops.alice", To: "acme.dev.zed", Effect: "wat", Note: "why"})
	_, err = Lower(g, acmeEndpoints)
	if err == nil || !strings.Contains(err.Error(), `note "why"`) {
		t.Errorf("message does not carry the note: %v", err)
	}
}

func decodeAcmeWith(t *testing.T, file string) GroupFile {
	t.Helper()
	g, err := DecodeGroups([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// Strict JSON (REQ-002, D1): a repeated key at any depth, a key that differs from a field only by case, and JSON null are
// refused, each with a message that names the key.
func TestDecodeGroupsStrictJSON(t *testing.T) {
	const head = `{"schema":"mash.groups/1","owner":"acme",`
	rule := `{"verbs":["mail"],"from":"ops","to":"dev"}`
	for name, tc := range map[string]struct{ in, want string }{
		"duplicate to":         {head + `"rules":[{"verbs":["mail"],"from":"ops","to":"dev","to":"qa"}],"exceptions":[]}`, `key "to" is repeated`},
		"duplicate top key":    {head + `"rules":[],"rules":[],"exceptions":[]}`, `key "rules" is repeated`},
		"duplicate owner":      {head + `"owner":"acme2","rules":[],"exceptions":[]}`, `key "owner" is repeated`},
		"TO beside to":         {head + `"rules":[{"verbs":["mail"],"from":"ops","to":"dev","TO":"qa"}],"exceptions":[]}`, `key "TO"`},
		"case alone":           {head + `"rules":[{"Verbs":["mail"],"from":"ops","to":"dev"}],"exceptions":[]}`, `key "Verbs"`},
		"top-level case":       {`{"schema":"mash.groups/1","Owner":"acme","rules":[],"exceptions":[]}`, `key "Owner"`},
		"exceptions null":      {head + `"rules":[],"exceptions":null}`, `exceptions`},
		"rules null":           {head + `"rules":null,"exceptions":[]}`, `rules`},
		"owner null":           {`{"schema":"mash.groups/1","owner":null,"rules":[],"exceptions":[]}`, `owner`},
		"rule null":            {head + `"rules":[null],"exceptions":[]}`, `rules[0]`},
		"exception null":       {head + `"rules":[` + rule + `],"exceptions":[null]}`, `exceptions[0]`},
		"unknown field":        {head + `"rules":[],"exceptions":[],"extra":1}`, `unknown field`},
		"unknown field nested": {head + `"rules":[{"verbs":["mail"],"from":"ops","to":"dev","effects":"deny"}],"exceptions":[]}`, `unknown field`},
		"trailing data":        {head + `"rules":[],"exceptions":[]} {}`, `trailing data`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeGroups([]byte(tc.in))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
	if _, err := DecodeGroups([]byte(head + `"rules":[` + rule + `],"exceptions":[]}`)); err != nil {
		t.Errorf("good file refused: %v", err)
	}
}
