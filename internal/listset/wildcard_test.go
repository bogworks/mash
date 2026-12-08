package listset

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// REQ-015: a wildcard may appear in a line written from a rule, in the owner line of a shared verb and in the fixed
// lines; an exception line never carries one; no name holds * or >.

func TestCheckEndpointsWildcardLines(t *testing.T) {
	ls := endpointVariants(t)["deny of a rule-reached address"]
	good, err := CompileEndpoints(ls)
	if err != nil {
		t.Fatal(err)
	}
	const alice, bob, dave = "acme.ops.alice", "acme.ops.bob", "acme.dev.dave"

	// What a good template carries is accepted: the rule's wildcard lines and the fixed lines.
	a := endpointOf(good, alice).Permissions
	for _, l := range []string{"agents.mail.acme.dev.*", "agents.prompt.acme.dev.*", "agents.status.acme.*.*", "$SRV.>", "_INBOX.acme.acme_ops_alice.>"} {
		if !slices.Contains(a.Pub.Allow, l) && !slices.Contains(a.Sub.Allow, l) {
			t.Errorf("good template of %s lacks %q", alice, l)
		}
	}
	if !slices.Contains(a.Sub.Allow, "agents.hb.acme.*.*") {
		t.Errorf("good template of %s lacks the heartbeat rule line", alice)
	}
	if err := CheckEndpoints(ls, good); err != nil {
		t.Fatalf("good output refused: %v", err)
	}

	cases := []struct {
		name, sender, list, line string
	}{
		{"exception-style pub allow", alice, "pub allow", "agents.mail.acme.ops.*"},
		{"exception-style pub allow, other group", dave, "pub allow", "agents.mail.acme.ops.*"},
		{"exception-style sub allow", alice, "sub allow", "agents.prompt.acme.dev.*"},
		{"two wildcard tokens, no rule", dave, "pub allow", "agents.mail.acme.*.*"},
		{"two wildcard tokens, sub", dave, "sub allow", "agents.prompt.acme.*.*"},
		{"full wildcard tail on pub", alice, "pub allow", "agents.mail.acme.dev.>"},
		{"full wildcard tail on sub", alice, "sub allow", "agents.status.acme.>"},
		{"bare full wildcard", alice, "pub allow", ">"},
		{"agents full wildcard", bob, "sub allow", "agents.>"},
		{"pub deny", alice, "pub deny", "agents.mail.acme.dev.*"},
		{"pub deny that removes nothing", bob, "pub deny", "agents.mail.acme.zzz.*"},
		{"pub deny with >", bob, "pub deny", "agents.mail.acme.>"},
		{"sub deny", bob, "sub deny", "agents.hb.acme.zzz.*"},
		{"sub deny with >", alice, "sub deny", "agents.hb.acme.>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := cloneEndpoints(good)
			p := &endpointOf(c, tc.sender).Permissions
			switch tc.list {
			case "pub allow":
				p.Pub.Allow = append(p.Pub.Allow, tc.line)
			case "sub allow":
				p.Sub.Allow = append(p.Sub.Allow, tc.line)
			case "pub deny":
				p.Pub.Deny = append(p.Pub.Deny, tc.line)
			case "sub deny":
				p.Sub.Deny = append(p.Sub.Deny, tc.line)
			}
			err := CheckEndpoints(ls, c)
			var ce *CheckError
			if !errors.As(err, &ce) {
				t.Fatalf("want *CheckError, got %T %v", err, err)
			}
			if !strings.Contains(err.Error(), quote(tc.line)) {
				t.Errorf("error %q does not name the line %q", err, tc.line)
			}
		})
	}
}

func TestWildcardNamesRefused(t *testing.T) {
	base := func() ListSet {
		return lowerAcme(t, func(g *GroupFile) {
			g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.erin", Effect: ExceptionAllow}}
		})
	}
	mut := func(f func(*ListSet)) ListSet {
		ls := cloneListSet(base())
		f(&ls)
		return ls
	}
	senderIdx := func(ls *ListSet, s string) int {
		return slices.IndexFunc(ls.Senders, func(x SenderLists) bool { return x.Sender == s })
	}
	cases := []struct {
		name string
		ls   ListSet
	}{
		{"owner *", mut(func(ls *ListSet) { ls.Owner = "*" })},
		{"owner >", mut(func(ls *ListSet) { ls.Owner = ">" })},
		{"owner with *", mut(func(ls *ListSet) { ls.Owner = "ac*" })},
		{"sender group *", mut(func(ls *ListSet) { ls.Senders[0].Sender = "acme.*.alice" })},
		{"sender group >", mut(func(ls *ListSet) { ls.Senders[0].Sender = "acme.>.alice" })},
		{"sender instance *", mut(func(ls *ListSet) { ls.Senders[0].Sender = "acme.ops.*" })},
		{"sender instance >", mut(func(ls *ListSet) { ls.Senders[0].Sender = "acme.ops.>" })},
		{"sender instance with *", mut(func(ls *ListSet) { ls.Senders[0].Sender = "acme.ops.al*" })},
		{"sender owner *", mut(func(ls *ListSet) { ls.Senders[0].Sender = "*.ops.alice" })},
		{"allow instance *", mut(func(ls *ListSet) {
			i := senderIdx(ls, "acme.ops.alice")
			ls.Senders[i].Allow = append(ls.Senders[i].Allow, "acme.dev.*")
		})},
		{"allow group >", mut(func(ls *ListSet) {
			i := senderIdx(ls, "acme.ops.alice")
			ls.Senders[i].Allow = append(ls.Senders[i].Allow, "acme.>.erin")
		})},
		{"deny instance *", mut(func(ls *ListSet) {
			i := senderIdx(ls, "acme.ops.alice")
			ls.Senders[i].Deny = append(ls.Senders[i].Deny, "acme.dev.*")
		})},
		{"switch group *", mut(func(ls *ListSet) { ls.Switches[0].Group = "acme.*" })},
		{"switch group >", mut(func(ls *ListSet) { ls.Switches[0].Group = "acme.>" })},
		{"rule from *", mut(func(ls *ListSet) { ls.Rules[0].From = "*" })},
		{"rule from acme.*", mut(func(ls *ListSet) { ls.Rules[0].From = "acme.*" })},
		{"rule to acme.*", mut(func(ls *ListSet) { ls.Rules[0].To = "acme.*" })},
		{"rule to >", mut(func(ls *ListSet) { ls.Rules[0].To = ">" })},
		{"rule to acme.>", mut(func(ls *ListSet) { ls.Rules[0].To = "acme.>" })},
	}
	if _, err := CompileEndpoints(base()); err != nil {
		t.Fatalf("base list set refused: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ve *ValidationError
			if _, err := validate(tc.ls); !errors.As(err, &ve) {
				t.Fatalf("validate: want *ValidationError, got %T %v", err, err)
			}
			if c, err := CompileEndpoints(tc.ls); c != nil || !errors.As(err, &ve) {
				t.Errorf("CompileEndpoints: want nil and *ValidationError, got %v, %T %v", c, err, err)
			}
		})
	}
	// "*" stays legal as a rule's To.
	ok := mut(func(ls *ListSet) { ls.Rules[0].To = "*" })
	if _, err := CompileEndpoints(ok); err != nil {
		t.Errorf("rule to \"*\" refused: %v", err)
	}
}

func TestCheckEndpointsDenyLineNotFromException(t *testing.T) {
	ls := endpointVariants(t)["deny of a rule-reached address"]
	good, err := CompileEndpoints(ls)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckEndpoints(ls, good); err != nil {
		t.Fatalf("untampered output refused: %v", err)
	}
	const line = "agents.mail.acme.dev.zed"
	c := cloneEndpoints(good)
	p := &endpointOf(c, "acme.ops.alice").Permissions
	p.Pub.Deny = append(p.Pub.Deny, line)
	err = CheckEndpoints(ls, c)
	var ce *CheckError
	if !errors.As(err, &ce) {
		t.Fatalf("want *CheckError, got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), quote(line)) || !strings.Contains(err.Error(), "not from a deny exception") {
		t.Errorf("error %q does not name the line", err)
	}
	// bob has no deny exception: any deny line, on either list, is refused.
	c = cloneEndpoints(good)
	p = &endpointOf(c, "acme.ops.bob").Permissions
	p.Sub.Deny = append(p.Sub.Deny, "agents.hb.acme.dev.carol")
	if err := CheckEndpoints(ls, c); err == nil || !strings.Contains(err.Error(), "agents.hb.acme.dev.carol") {
		t.Errorf("sub deny line of a sender without exceptions: %v", err)
	}
}

func TestCloseOverlappingAllowRefused(t *testing.T) {
	cases := []struct {
		name  string
		rules []GroupRule
		want  string // "" accepted
	}{
		{"close group under allow *", []GroupRule{
			{From: "acme.ops", To: "*", Verbs: []Verb{Status}, Effect: Allow},
			{From: "acme.ops", To: "acme.dev", Verbs: []Verb{Status}, Effect: Close}}, "overlaps"},
		{"allow group beside close *", []GroupRule{
			{From: "acme.ops", To: "acme.dev", Verbs: []Verb{Status}, Effect: Allow},
			{From: "acme.ops", To: "*", Verbs: []Verb{Status}, Effect: Close}}, "overlaps"},
		{"equal pair", []GroupRule{
			{From: "acme.ops", To: "acme.dev", Verbs: []Verb{Status}, Effect: Allow},
			{From: "acme.ops", To: "acme.dev", Verbs: []Verb{Status}, Effect: Close}}, "stated twice"},
		{"close of another group", []GroupRule{
			{From: "acme.ops", To: "acme.dev", Verbs: []Verb{Status}, Effect: Allow},
			{From: "acme.ops", To: "acme.qa", Verbs: []Verb{Status}, Effect: Close}}, ""},
		{"close beside allow * of another verb", []GroupRule{
			{From: "acme.ops", To: "*", Verbs: []Verb{Heartbeat}, Effect: Allow},
			{From: "acme.ops", To: "acme.dev", Verbs: []Verb{Status}, Effect: Close}}, ""},
		{"close beside allow * of another from", []GroupRule{
			{From: "acme.dev", To: "*", Verbs: []Verb{Status}, Effect: Allow},
			{From: "acme.ops", To: "acme.dev", Verbs: []Verb{Status}, Effect: Close}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ls := lowerAcme(t, nil)
			ls.Rules = tc.rules
			_, err := validate(ls)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}
