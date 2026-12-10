package listset

import "testing"

// AT-025: a group that may mail only listed endpoints. With a policy in force and no rule, an allow exception for
// one pair opens that pair for mail and prompt together (contract section 9: an exception has no verbs), and nothing
// else; a rule with verbs [mail] opens mail only.
func TestListedEndpointsOnly(t *testing.T) {
	endpoints := []string{"acme.dev.design", "acme.dev.build", "acme.ops.deploy"}
	explain := func(t *testing.T, g GroupFile, from, to string) map[Verb]bool {
		t.Helper()
		g.Schema, g.Owner = GroupsSchema, "acme"
		ls, err := Lower(g, endpoints)
		if err != nil {
			t.Fatal(err)
		}
		c, err := Compile(ls)
		if err != nil {
			t.Fatal(err)
		}
		e, err := Explain(ls, c, from, to)
		if err != nil {
			t.Fatal(err)
		}
		got := map[Verb]bool{}
		for _, v := range e.Verbs {
			got[v.Verb] = v.Allowed
		}
		return got
	}
	check := func(t *testing.T, g GroupFile, from, to string, mail, prompt bool) {
		t.Helper()
		got := explain(t, g, from, to)
		if got[Mail] != mail || got[Prompt] != prompt {
			t.Errorf("%s -> %s: mail %v prompt %v, want mail %v prompt %v", from, to, got[Mail], got[Prompt], mail, prompt)
		}
	}

	t.Run("exception", func(t *testing.T) {
		g := GroupFile{Exceptions: []FileException{{From: "acme.ops.deploy", To: "acme.dev.design", Effect: ExceptionAllow}}}
		check(t, g, "acme.ops.deploy", "acme.dev.design", true, true)
		check(t, g, "acme.ops.deploy", "acme.dev.build", false, false)
		check(t, g, "acme.dev.design", "acme.ops.deploy", false, false) // one way only
	})
	t.Run("rule with mail only", func(t *testing.T) {
		g := GroupFile{Rules: []FileRule{{From: "dev", To: "ops", Verbs: []Verb{Mail}}}}
		check(t, g, "acme.dev.design", "acme.ops.deploy", true, false)
		check(t, g, "acme.dev.build", "acme.ops.deploy", true, false)
		check(t, g, "acme.ops.deploy", "acme.dev.design", false, false)
	})
}
