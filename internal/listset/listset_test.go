package listset

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
)

// AT-002: each bad entry is refused, every one is named in one error, and nothing is produced.
func TestAT002_BadEntriesRefuseTheWholeSet(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ListSet)
		entry  string // part of the Problem.Entry that must name it
		reason string
	}{
		{"wildcard group part star", func(l *ListSet) { l.Senders[0].Allow = append(l.Senders[0].Allow, "foo.c.*") }, `"foo.c.*"`, "wildcard"},
		{"wildcard tail", func(l *ListSet) { l.Senders[0].Allow = append(l.Senders[0].Allow, "foo.>") }, `"foo.>"`, "wildcard"},
		{"wildcard in a deny", func(l *ListSet) { l.Senders[0].Deny = append(l.Senders[0].Deny, "foo.*.sdk") }, `"foo.*.sdk"`, "wildcard"},
		{"wildcard sender", func(l *ListSet) { l.Senders = append(l.Senders, SenderLists{Sender: "foo.c.*"}) }, `sender "foo.c.*"`, "wildcard"},
		{"wildcard group", func(l *ListSet) { l.Switches = append(l.Switches, SwitchEntry{"foo.*", Mail, Shared}) }, `switch "foo.*"`, "wildcard"},
		{"other owner", func(l *ListSet) { l.Senders[1].Allow = append(l.Senders[1].Allow, "bar.c.lead") }, `"bar.c.lead"`, "owner"},
		{"other owner sender", func(l *ListSet) { l.Senders = append(l.Senders, SenderLists{Sender: "bar.c.lead"}) }, `sender "bar.c.lead"`, "owner"},
		{"other owner group", func(l *ListSet) { l.Switches = append(l.Switches, SwitchEntry{"bar.c", Mail, Shared}) }, `switch "bar.c"`, "owner"},
		{"grammar failing part", func(l *ListSet) { l.Senders[2].Allow = append(l.Senders[2].Allow, "foo.C.lead") }, `"foo.C.lead"`, "lower-case"},
		{"grammar failing name", func(l *ListSet) { l.Senders[2].Allow = append(l.Senders[2].Allow, "foo.c.-lead") }, `"foo.c.-lead"`, "letter"},
		{"two parts", func(l *ListSet) { l.Senders[2].Allow = append(l.Senders[2].Allow, "foo.c") }, `"foo.c"`, "three"},
		{"switch for one sender", func(l *ListSet) { l.Switches = append(l.Switches, SwitchEntry{"foo.c.core", Mail, Shared}) }, `switch "foo.c.core"`, "single sender"},
		{"duplicate group and verb, same value", func(l *ListSet) { l.Switches = append(l.Switches, SwitchEntry{"foo.c", Mail, Closed}) }, `switch "foo.c" "mail"`, "twice"},
		{"duplicate group and verb, other value", func(l *ListSet) { l.Switches = append(l.Switches, SwitchEntry{"foo.c", Status, Closed}) }, `switch "foo.c" "status"`, "twice"},
		{"missing verb", func(l *ListSet) { l.Switches = l.Switches[:3] }, `group "foo.c" "heartbeat"`, "no switch"},
		{"unknown verb", func(l *ListSet) { l.Switches[0].Verb = "post" }, `"post"`, "unknown verb"},
		{"unknown switch", func(l *ListSet) { l.Switches[0].Switch = "open" }, `"mail"`, "unknown switch"},
		{"sender twice", func(l *ListSet) { l.Senders = append(l.Senders, SenderLists{Sender: "foo.c.lead"}) }, `sender "foo.c.lead"`, "twice"},
		{"allow twice", func(l *ListSet) { l.Senders[0].Allow = []string{"foo.c.lead", "foo.c.lead"} }, `allow of "foo.c.core"`, "twice"},
		{"allow and deny", func(l *ListSet) { l.Senders[0].Deny = []string{"foo.c.lead"} }, `deny of "foo.c.core"`, "allow list"},
		{"bad owner", func(l *ListSet) { l.Owner = "" }, `owner ""`, "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ls := at001()
			tc.mutate(&ls)
			c, err := Compile(ls)
			if c != nil {
				t.Fatal("Compile returned output for a refused list set")
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("want *ValidationError, got %T %v", err, err)
			}
			for _, p := range ve.Problems {
				if strings.Contains(p.Entry, tc.entry) && strings.Contains(p.Reason, tc.reason) {
					return
				}
			}
			t.Fatalf("no problem with entry %q and reason %q in %v", tc.entry, tc.reason, ve)
		})
	}
}

func TestAT002_AllNamedInOneError(t *testing.T) {
	ls := at001()
	ls.Senders[0].Allow = append(ls.Senders[0].Allow, "foo.c.*", "foo.>", "bar.c.lead", "foo.C.x")
	ls.Switches = append(ls.Switches,
		SwitchEntry{"foo.c.core", Mail, Shared}, // one sender only
		SwitchEntry{"foo.c", Mail, Closed},      // duplicate
	)
	ls.Switches = slices.DeleteFunc(ls.Switches, func(e SwitchEntry) bool { return e.Verb == Heartbeat }) // missing verb
	c, err := Compile(ls)
	if c != nil || err == nil {
		t.Fatal("want refusal with no output")
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want *ValidationError, got %T", err)
	}
	if len(ve.Problems) != 7 {
		t.Fatalf("want 7 problems, got %d: %v", len(ve.Problems), ve)
	}
	msg := err.Error()
	for _, want := range []string{`"foo.c.*"`, `"foo.>"`, `"bar.c.lead"`, `"foo.C.x"`, `switch "foo.c.core"`, `switch "foo.c" "mail"`, `group "foo.c" "heartbeat"`} {
		if !strings.Contains(msg, want) {
			t.Errorf("error does not name %s: %s", want, msg)
		}
	}
}

func TestDenyRule(t *testing.T) {
	// A deny in a group with no shared verb, a deny outside the sender's group, and one on a sender not in the group.
	for name, mk := range map[string]func() ListSet{
		"no shared verb": func() ListSet {
			ls := at001()
			ls.Switches = switches("foo.c", Closed, Closed, Closed, Closed)
			ls.Senders[1].Deny = []string{"foo.c.sdk"}
			return ls
		},
		"outside the group": func() ListSet {
			ls := at003Deny()
			ls.Senders[1].Deny = []string{"foo.d.solo"}
			return ls
		},
	} {
		t.Run(name, func(t *testing.T) {
			if c, err := Compile(mk()); c != nil || err == nil {
				t.Fatalf("want refusal, got %v %v", c, err)
			}
		})
	}
}

// Validate and Compile are pure: the input is untouched.
func TestCompileDoesNotModifyInput(t *testing.T) {
	ls := at003Deny()
	before := strings.Join(flatten(ls), "|")
	if _, err := Compile(ls); err != nil {
		t.Fatal(err)
	}
	if after := strings.Join(flatten(ls), "|"); after != before {
		t.Fatalf("input changed:\n%s\n%s", before, after)
	}
}

func flatten(ls ListSet) []string {
	out := []string{ls.Owner}
	for _, s := range ls.Switches {
		out = append(out, s.Group, string(s.Verb), string(s.Switch))
	}
	for _, s := range ls.Senders {
		out = append(out, s.Sender)
		out = append(out, s.Allow...)
		out = append(out, "/")
		out = append(out, s.Deny...)
	}
	return out
}

// AT-004 over the corpus.
func TestAT004_Corpus(t *testing.T) {
	for _, tc := range corpus() {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Compile(tc.ls)
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			if err := Check(tc.ls, c); err != nil {
				t.Fatalf("Check: %v", err)
			}
			for sender, want := range tc.want {
				got, err := effective(tc.ls, c, sender)
				if err != nil {
					t.Fatalf("%s: %v", sender, err)
				}
				for _, v := range Verbs {
					w := slices.Clone(want[v])
					slices.Sort(w)
					if !slices.Equal(got[v], w) {
						t.Errorf("%s %s: reaches %v, want %v", sender, v, got[v], w)
					}
				}
			}
			if len(tc.want) != len(c.Endpoints) {
				t.Errorf("corpus lists %d senders, compiled %d endpoints", len(tc.want), len(c.Endpoints))
			}
		})
	}
}

// Mutations: Check must refuse each of these.
func TestMutationsAreRefused(t *testing.T) {
	type mut struct {
		name   string
		ls     func() ListSet
		mutate func(*Compiled)
		want   string // substring of the error
	}
	// tpl is the endpoint template of the first sender of group g (the sender names in the wanted errors are its).
	tpl := func(c *Compiled, g string) *EndpointTemplate {
		for i := range c.Endpoints {
			if strings.HasPrefix(c.Endpoints[i].Sender, g+".") {
				return &c.Endpoints[i]
			}
		}
		t.Fatalf("no endpoint in group %s", g)
		return nil
	}
	endpoint := func(c *Compiled, s string) *EndpointTemplate {
		if e := endpointOf(c, s); e != nil {
			return e
		}
		t.Fatalf("no endpoint %s", s)
		return nil
	}
	muts := []mut{
		{"owner line kept on a closed verb", at001, func(c *Compiled) {
			p := &tpl(c, "foo.c").Permissions
			p.Pub.Allow.Add("agents.mail.foo.c.*")
		}, "foo.c.core, verb mail"},
		{"owner line kept on a closed heartbeat", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions.Sub.Allow.Add("agents.hb.foo.c.*")
		}, "verb heartbeat"},
		{"a wildcard line", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions.Pub.Allow.Add("agents.>")
		}, "agents.>"},
		{"a wildcard in another group", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions.Pub.Allow.Add("agents.mail.foo.*.*")
		}, "agents.mail.foo.*.*"},
		{"another owner", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions.Pub.Allow.Add("agents.mail.bar.c.lead")
		}, "agents.mail.bar.c.lead"},
		{"a foreign plumbing line", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions.Pub.Allow.Add("$JS.API.STREAM.INFO.inbox-foo_c_lead")
		}, "fixed lines"},
		{"another inbox consumer", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions.Pub.Allow.Add("$JS.API.CONSUMER.MSG.NEXT.>")
		}, "fixed lines"},
		{"publish another heartbeat", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions.Pub.Allow.Add("agents.hb.foo.c.lead")
		}, "heartbeat"},
		{"subscribe to another prompt subject", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions.Sub.Allow.Add("agents.prompt.foo.c.lead")
		}, "prompt"},
		{"subscribe to mail", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions.Sub.Allow.Add("agents.mail.foo.c.core")
		}, "mail"},
		{"an extra allow line", at001, func(c *Compiled) {
			endpoint(c, "foo.c.sdk").Permissions.Pub.Allow.Add("agents.mail.foo.c.core")
		}, "foo.c.sdk, verb mail"},
		{"an extra wildcard line", at001, func(c *Compiled) {
			endpoint(c, "foo.c.sdk").Permissions.Pub.Allow.Add("agents.mail.foo.c.*")
		}, "foo.c.sdk, verb mail"},
		{"an extra line naming an address no list gives", at001, func(c *Compiled) {
			endpoint(c, "foo.c.sdk").Permissions.Pub.Allow.Add("agents.mail.foo.c.zz-unlisted")
		}, "zz-unlisted"},
		{"a missing allow line", at001, func(c *Compiled) {
			e := endpoint(c, "foo.c.core")
			e.Permissions.Pub.Allow = slices.DeleteFunc(e.Permissions.Pub.Allow, func(l string) bool { return l == "agents.mail.foo.c.lead" })
		}, "cannot publish mail to foo.c.lead"},
		{"a deny line dropped from the sender that has a real one", at003Deny, func(c *Compiled) {
			endpoint(c, "foo.c.core").Permissions.Pub.Deny = nil
		}, "foo.c.core, verb mail"},
		{"a missing endpoint", at001, func(c *Compiled) {
			c.Endpoints = c.Endpoints[:2]
		}, "has no endpoint template"},
		{"an endpoint that is not a sender", at001, func(c *Compiled) {
			c.Endpoints = append(c.Endpoints, EndpointTemplate{Sender: "foo.c.ghost", Name: "ghost"})
		}, "not a sender"},
		{"a wrong endpoint name", at001, func(c *Compiled) {
			endpoint(c, "foo.c.sdk").Name = "lead"
		}, "instance part"},
		{"no endpoints at all", at001, func(c *Compiled) {
			c.Endpoints = nil
		}, "has no endpoint template"},
		{"an endpoint with no allow line at all (the server would open everything)", at001, func(c *Compiled) {
			tpl(c, "foo.c").Permissions = jwt.Permissions{}
		}, "required publish grant"},
	}
	for _, tc := range muts {
		t.Run(tc.name, func(t *testing.T) {
			ls := tc.ls()
			c, err := Compile(ls)
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			tc.mutate(c)
			err = Check(ls, c)
			var ce *CheckError
			if !errors.As(err, &ce) {
				t.Fatalf("want *CheckError, got %T %v", err, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error does not mention %q: %v", tc.want, err)
			}
		})
	}
}

// Check on a list set that does not validate returns the validation error.
func TestCheckRefusesInvalidListSet(t *testing.T) {
	good, err := Compile(at001())
	if err != nil {
		t.Fatal(err)
	}
	ls := at001()
	ls.Senders[0].Allow = []string{"foo.c.*"}
	var ve *ValidationError
	if err := Check(ls, good); !errors.As(err, &ve) {
		t.Fatalf("want *ValidationError, got %v", err)
	}
	if err := Check(at001(), nil); err == nil {
		t.Fatal("nil Compiled must be refused")
	}
}

func TestSubjectMatches(t *testing.T) {
	for _, tc := range []struct {
		filter, subject string
		want            bool
	}{
		{"agents.mail.foo.c.*", "agents.mail.foo.c.core", true},
		{"agents.mail.foo.c.*", "agents.mail.foo.d.core", false},
		{"agents.mail.foo.c.*", "agents.mail.foo.c.core.x", false},
		{"agents.mail.foo.c.*", "agents.mail.foo.c", false},
		{"agents.mail.foo.*.*", "agents.mail.foo.c.core", true},
		{"agents.>", "agents.mail.foo.c.core", true},
		{"agents.>", "agents", false},
		{"agents.mail.>", "agents.prompt.foo.c.core", false},
		{">", "a", true},
		{"agents.mail.foo.c.core", "agents.mail.foo.c.core", true},
		{"agents.mail.foo.c.core", "agents.mail.foo.c.core2", false},
		{"agents.mail.foo.c.core.>", "agents.mail.foo.c.core", false},
	} {
		if got := subjectMatches(tc.filter, tc.subject); got != tc.want {
			t.Errorf("subjectMatches(%q, %q) = %v, want %v", tc.filter, tc.subject, got, tc.want)
		}
	}
}

// The endpoint templates for the AT-001 shape hold no line naming a peer the sender has no exception for (AT-001), and
// drop the owner line on closed verbs.
func TestAT001TemplateNamesNoPeer(t *testing.T) {
	c, err := Compile(at001())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Endpoints) != 3 {
		t.Fatalf("want one endpoint per sender, got %d", len(c.Endpoints))
	}
	for _, e := range c.Endpoints {
		p := e.Permissions
		for _, l := range append(slices.Clone(p.Pub.Allow), p.Sub.Allow...) {
			for _, peer := range []string{"sdk", "lead", "core"} {
				if peer == e.Name || !strings.HasSuffix(l, "."+peer) && !strings.Contains(l, "."+peer+".") && !strings.Contains(l, "_"+peer) {
					continue
				}
				// Only core's allow exception for lead names a peer.
				if e.Sender == "foo.c.core" && peer == "lead" && strings.HasPrefix(l, "agents.") && strings.HasSuffix(l, "foo.c.lead") {
					continue
				}
				t.Errorf("%s: template line names a peer: %s", e.Sender, l)
			}
		}
		if !slices.Contains(p.Pub.Allow, "agents.status.foo.c.*") {
			t.Errorf("%s: shared status has no owner line", e.Sender)
		}
		for _, l := range []string{"agents.mail.foo.c.*", "agents.prompt.foo.c.*"} {
			if slices.Contains(p.Pub.Allow, l) {
				t.Errorf("%s: closed verb keeps %s", e.Sender, l)
			}
		}
		if slices.Contains(p.Sub.Allow, "agents.hb.foo.c.*") {
			t.Errorf("%s: closed heartbeat keeps its owner line", e.Sender)
		}
		if len(p.Pub.Deny)+len(p.Sub.Deny) != 0 {
			t.Errorf("%s: a sender with no deny entry has deny lines", e.Sender)
		}
	}
}

// Every required fixed grant, removed from the template or denied, is refused by Check.
func TestCheckRequiresFixedGrants(t *testing.T) {
	pubLines := fixedPub("agents.hb.foo.c.core", PolicySubject("foo"), "foo", "foo_c_core")
	subLines := []string{
		"_INBOX.foo.foo_c_core.>",
		"agents.prompt.foo.c.core",
		"agents.status.foo.c.core",
		"$SRV.>",
	}
	type cas struct {
		dir, line string
	}
	var cases []cas
	for _, l := range pubLines {
		cases = append(cases, cas{"pub", l})
	}
	for _, l := range subLines {
		cases = append(cases, cas{"sub", l})
	}
	for _, mode := range []string{"removed", "denied"} {
		for _, tc := range cases {
			t.Run(mode+" "+tc.dir+" "+tc.line, func(t *testing.T) {
				ls := at001()
				c, err := Compile(ls)
				if err != nil {
					t.Fatalf("Compile: %v", err)
				}
				var p *jwt.Permissions
				if e := endpointOf(c, "foo.c.core"); e != nil {
					p = &e.Permissions
				}
				if p == nil {
					t.Fatal("no endpoint foo.c.core")
				}
				allow, deny := &p.Pub.Allow, &p.Pub.Deny
				if tc.dir == "sub" {
					allow, deny = &p.Sub.Allow, &p.Sub.Deny
				}
				if !slices.Contains(*allow, tc.line) {
					t.Fatalf("endpoint has no line %q", tc.line)
				}
				if mode == "removed" {
					*allow = slices.DeleteFunc(*allow, func(s string) bool { return s == tc.line })
				} else {
					deny.Add(tc.line)
				}
				err = Check(ls, c)
				var ce *CheckError
				if !errors.As(err, &ce) {
					t.Fatalf("want *CheckError, got %T %v", err, err)
				}
				if !strings.Contains(err.Error(), "required ") || !strings.Contains(err.Error(), "is missing or denied") {
					t.Fatalf("error does not report a missing required grant: %v", err)
				}
			})
		}
	}
}

// Every endpoint template carries the policy responder's subject as a fixed publish line, and Check refuses one
// without it.
func TestTemplateHasPolicyGrant(t *testing.T) {
	c, err := Compile(at001())
	if err != nil {
		t.Fatal(err)
	}
	want := PolicySubject(c.Owner)
	if want != "agents.policy."+c.Owner {
		t.Fatalf("PolicySubject = %q", want)
	}
	for _, e := range c.Endpoints {
		if !slices.Contains(e.Permissions.Pub.Allow, want) {
			t.Errorf("endpoint %s lacks publish line %q", e.Sender, want)
		}
		if slices.Contains(e.Permissions.Sub.Allow, want) {
			t.Errorf("endpoint %s subscribes to %q", e.Sender, want)
		}
	}
	for i := range c.Endpoints {
		c.Endpoints[i].Permissions.Pub.Allow = slices.DeleteFunc(c.Endpoints[i].Permissions.Pub.Allow, func(l string) bool { return l == want })
	}
	err = Check(at001(), c)
	if err == nil || !strings.Contains(err.Error(), "policy responder") {
		t.Fatalf("Check without the policy grant = %v", err)
	}
}

// A compiled template grants publish only under the inboxes of the sender's own SAP owner (the owner of the account,
// as internal/admin binds _INBOX.<owner>.>), and Check refuses a template that still carries the wide _INBOX.> line.
func TestPublishInboxBoundToOwner(t *testing.T) {
	ls := at001()
	c, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	var p *jwt.Permissions
	if e := endpointOf(c, "foo.c.core"); e != nil {
		p = &e.Permissions
	}
	if p == nil {
		t.Fatal("no endpoint foo.c.core")
	}
	if slices.Contains(p.Pub.Allow, "_INBOX.>") || !slices.Contains(p.Pub.Allow, "_INBOX.foo.>") {
		t.Fatalf("publish allow does not bind replies to _INBOX.foo.>: %v", p.Pub.Allow)
	}
	e := expandPermissions(*p)
	if !e.canPub("_INBOX.foo.x") {
		t.Error("cannot publish under its own owner's inbox")
	}
	if e.canPub("_INBOX.bar.x") {
		t.Error("can publish under another owner's inbox")
	}

	for j, l := range p.Pub.Allow {
		if l == "_INBOX.foo.>" {
			p.Pub.Allow[j] = "_INBOX.>"
		}
	}
	err = Check(ls, c)
	var ce *CheckError
	if !errors.As(err, &ce) {
		t.Fatalf("want *CheckError for a template with _INBOX.>, got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "_INBOX.") {
		t.Errorf("error does not name the inbox line: %v", err)
	}
}

// effective is the addresses the list set names that sender reaches per verb through its endpoint template.
func effective(ls ListSet, c *Compiled, sender string) (map[Verb][]string, error) {
	m, err := validate(ls)
	if err != nil {
		return nil, err
	}
	return ReachOf(c, sender, universeNamed(m))
}
