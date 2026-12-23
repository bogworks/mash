package listset

import (
	"errors"
	"reflect"
	"sort"
	"testing"
)

// Real behaviour: a join never changes an existing template by itself. Rules are written per group, and a literal
// exception line to a not-yet-existing receiver is already in force. The refusal is therefore a guard against an
// in-force set that does not match the file; the test below builds that mismatch.
func TestEndpointJoinRefusesChangedTemplate(t *testing.T) {
	eps := []string{"acme.dev.alice", "acme.ops.bob", "acme.ops.dan"}
	old := GroupFile{Owner: "acme", Rules: []FileRule{{Verbs: []Verb{Mail}, From: "dev", To: "ops", Effect: Allow}}}
	cur := GroupFile{Owner: "acme", Rules: []FileRule{{Verbs: []Verb{Mail}, From: "*", To: "*", Effect: Allow}}}
	ls, err := Lower(old, eps)
	if err != nil {
		t.Fatal(err)
	}
	inForce, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	_, err = EndpointJoin(cur, eps, "acme.qa.carol", inForce)
	var tce *TemplateChangeError
	if !errors.As(err, &tce) {
		t.Fatalf("err = %v, want *TemplateChangeError", err)
	}
	if len(tce.Endpoints) == 0 || !sort.StringsAreSorted(tce.Endpoints) {
		t.Errorf("named %v", tce.Endpoints)
	}
	for _, n := range tce.Endpoints {
		if n == "acme.qa.carol" {
			t.Errorf("the new endpoint is named: %v", tce.Endpoints)
		}
	}
	t.Logf("named %v", tce.Endpoints)
}

func TestEndpointJoin(t *testing.T) {
	rule := func(from, to string, vs ...Verb) FileRule {
		return FileRule{Verbs: vs, From: from, To: to, Effect: Allow}
	}
	exc := func(from, to string) FileException {
		return FileException{From: from, To: to, Effect: ExceptionAllow}
	}
	eps := []string{"acme.dev.alice", "acme.ops.bob"}
	cases := []struct {
		name      string
		g         GroupFile
		sender    string
		wantErr   bool
		wantStale []string // *TemplateChangeError endpoints
		wantUncov []Uncovered
	}{
		{"existing group with star rule", GroupFile{Owner: "acme", Rules: []FileRule{rule("*", "dev", Mail)}},
			"acme.dev.carol", false, nil, nil},
		{"new group under a star-from rule", GroupFile{Owner: "acme", Rules: []FileRule{rule("*", "dev", Mail)}},
			"acme.qa.carol", false, nil, nil},
		{"exception naming the new endpoint as from", GroupFile{Owner: "acme", Rules: []FileRule{rule("dev", "ops", Mail)},
			Exceptions: []FileException{exc("acme.dev.carol", "acme.ops.bob")}},
			"acme.dev.carol", false, nil, nil},
		{"exception to the new endpoint (line already in force)", GroupFile{Owner: "acme", Rules: []FileRule{rule("dev", "ops", Mail)},
			Exceptions: []FileException{exc("acme.dev.alice", "acme.dev.carol")}},
			"acme.dev.carol", false, nil, nil},
		{"sender already present", GroupFile{Owner: "acme", Rules: []FileRule{rule("dev", "ops", Mail)}},
			"acme.dev.alice", true, nil, nil},
		{"bad address", GroupFile{Owner: "acme"}, "acme.dev", true, nil, nil},
		{"wildcard address", GroupFile{Owner: "acme"}, "acme.dev.*", true, nil, nil},
		{"other owner", GroupFile{Owner: "acme"}, "zed.dev.carol", true, nil, nil},
		{"uncovered group reported", GroupFile{Owner: "acme", Rules: []FileRule{rule("dev", "ops", Mail)}},
			"acme.qa.carol", false, nil, []Uncovered{{"qa", []string{"acme.qa.carol"}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ls, err := Lower(c.g, eps)
			if err != nil {
				t.Fatal(err)
			}
			inForce, err := Compile(ls)
			if err != nil {
				t.Fatal(err)
			}
			res, err := EndpointJoin(c.g, eps, c.sender, inForce)
			var tce *TemplateChangeError
			switch {
			case c.wantStale != nil:
				if !errors.As(err, &tce) || !reflect.DeepEqual(tce.Endpoints, c.wantStale) {
					t.Fatalf("err = %v, want TemplateChangeError naming %v", err, c.wantStale)
				}
				return
			case c.wantErr:
				if err == nil || errors.As(err, &tce) {
					t.Fatalf("err = %v, want a plain refusal", err)
				}
				return
			case err != nil:
				t.Fatal(err)
			}
			if res.Template.Sender != c.sender {
				t.Errorf("template sender %q, want %q", res.Template.Sender, c.sender)
			}
			if len(res.Next.Endpoints) != len(inForce.Endpoints)+1 {
				t.Errorf("next has %d endpoints, want %d", len(res.Next.Endpoints), len(inForce.Endpoints)+1)
			}
			for _, old := range inForce.Endpoints {
				for _, n := range res.Next.Endpoints {
					if n.Sender == old.Sender && encEndpoint(n) != encEndpoint(old) {
						t.Errorf("template of %s changed", old.Sender)
					}
				}
			}
			if !reflect.DeepEqual(res.Uncovered, c.wantUncov) {
				t.Errorf("uncovered = %v, want %v", res.Uncovered, c.wantUncov)
			}
		})
	}
}

func TestEndpointJoinNilInForce(t *testing.T) {
	g := GroupFile{Owner: "acme", Rules: []FileRule{{Verbs: []Verb{Mail}, From: "*", To: "*", Effect: Allow}}}
	res, err := EndpointJoin(g, []string{"acme.dev.alice"}, "acme.qa.bob", nil)
	if err != nil || len(res.Next.Endpoints) != 2 {
		t.Fatalf("res %v err %v", res, err)
	}
}
