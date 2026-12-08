package listset

import (
	"reflect"
	"testing"
)

func TestUncoveredGroups(t *testing.T) {
	eps := []string{"acme.dev.alice", "acme.ops.bob", "acme.qa.carol"}
	rule := func(eff RuleEffect, from, to string, vs ...Verb) FileRule {
		return FileRule{Verbs: vs, From: from, To: to, Effect: eff}
	}
	dev := rule(Allow, "dev", "ops", Mail)
	qaCarol := []Uncovered{{"qa", []string{"acme.qa.carol"}}}
	cases := []struct {
		name string
		g    GroupFile
		eps  []string
		want []Uncovered
	}{
		{"one endpoint", GroupFile{Owner: "acme", Rules: []FileRule{dev}}, eps, qaCarol},
		{"two endpoints", GroupFile{Owner: "acme", Rules: []FileRule{dev}}, append([]string{"acme.qa.frank"}, eps...),
			[]Uncovered{{"qa", []string{"acme.qa.carol", "acme.qa.frank"}}}},
		{"rule from", GroupFile{Owner: "acme", Rules: []FileRule{dev, rule(Allow, "qa", "dev", Prompt)}}, eps, nil},
		{"rule to", GroupFile{Owner: "acme", Rules: []FileRule{dev, rule(Allow, "dev", "qa", Mail)}}, eps, nil},
		{"star from", GroupFile{Owner: "acme", Rules: []FileRule{rule(Allow, "*", "dev", Mail)}}, eps, nil},
		{"star to", GroupFile{Owner: "acme", Rules: []FileRule{rule(Allow, "dev", "*", Mail)}}, eps, nil},
		{"close rule", GroupFile{Owner: "acme", Rules: []FileRule{dev, rule(Deny, "qa", "dev", Status)}}, eps, qaCarol},
		{"status only", GroupFile{Owner: "acme", Rules: []FileRule{dev, rule(Allow, "qa", "dev", Status, Heartbeat)}}, eps,
			qaCarol},
		{"empty effect is allow", GroupFile{Owner: "acme", Rules: []FileRule{dev, rule("", "qa", "ops", Mail)}}, eps, nil},
		{"allow exception from", GroupFile{Owner: "acme", Rules: []FileRule{dev},
			Exceptions: []FileException{{From: "acme.qa.carol", To: "acme.ops.bob", Effect: ExceptionAllow}}}, eps, nil},
		{"allow exception to", GroupFile{Owner: "acme", Rules: []FileRule{dev},
			Exceptions: []FileException{{From: "acme.dev.alice", To: "acme.qa.carol", Effect: ExceptionAllow}}}, eps, nil},
		{"deny exception", GroupFile{Owner: "acme", Rules: []FileRule{dev},
			Exceptions: []FileException{{From: "acme.dev.alice", To: "acme.qa.carol", Effect: ExceptionDeny}}}, eps, nil},
		{"foreign and bad endpoints ignored", GroupFile{Owner: "acme", Rules: []FileRule{dev}},
			[]string{"acme.dev.alice", "other.qa.frank", "acme.qa", "acme.*.x"}, nil},
		{"no endpoint, never listed", GroupFile{Owner: "acme", Rules: []FileRule{rule(Allow, "dev", "ghost", Mail)}},
			[]string{"acme.dev.alice"}, nil},
		{"bad rule and exception skipped", GroupFile{Owner: "acme", Rules: []FileRule{dev, rule(Allow, "qa.x", "dev", Mail)},
			Exceptions: []FileException{{From: "acme.qa", To: "acme.dev.alice", Effect: ExceptionAllow}}}, eps, qaCarol},
		{"sorted", GroupFile{Owner: "acme"}, []string{"acme.qa.frank", "acme.ops.bob", "acme.dev.carol", "acme.qa.alice"},
			[]Uncovered{{"dev", []string{"acme.dev.carol"}}, {"ops", []string{"acme.ops.bob"}},
				{"qa", []string{"acme.qa.alice", "acme.qa.frank"}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := UncoveredGroups(c.g, c.eps); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestUncoveredText(t *testing.T) {
	one := Uncovered{"qa", []string{"acme.qa.frank"}}
	two := Uncovered{"qa", []string{"acme.qa.carol", "acme.qa.frank"}}
	lab := Uncovered{"lab", []string{"acme.lab.gus"}}
	for _, c := range []struct{ name, got, want string }{
		{"one", one.Warning(), "warning: group qa is in no rule: 1 endpoint denied mail and prompt both ways"},
		{"two", two.Warning(), "warning: group qa is in no rule: 2 endpoints denied mail and prompt both ways"},
		{"create warning", lab.CreateWarning("acme.lab.gus"),
			"warning: group lab is in no rule: acme.lab.gus can neither mail nor prompt, nor be mailed or prompted"},
		{"hint", lab.CreateHint("ops"),
			`hint: to let it work, add to "rules" in the policy file: { "verbs": ["mail"], "from": "lab", "to": "ops" }`},
		{"hint empty", lab.CreateHint(""),
			`hint: to let it work, add to "rules" in the policy file: { "verbs": ["mail"], "from": "lab", "to": "GROUP" }`},
	} {
		if c.got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, c.got, c.want)
		}
	}
	if got, want := two.Detail(), []string{"  acme.qa.carol", "  acme.qa.frank"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Detail: got %q, want %q", got, want)
	}
}
