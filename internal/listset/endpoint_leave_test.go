package listset

import (
	"errors"
	"slices"
	"testing"
)

// leaveCase compiles g over eps as the in-force set, has leaver leave, and checks that no remaining template changed.
func leaveCase(t *testing.T, g GroupFile, eps []string, leaver string) EndpointLeaveResult {
	t.Helper()
	ls, err := Lower(g, eps)
	if err != nil {
		t.Fatal(err)
	}
	inForce, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	res, err := EndpointLeave(g, eps, leaver, inForce)
	if err != nil {
		t.Fatalf("leave %s: %v", leaver, err)
	}
	if res.Absent {
		t.Fatalf("leave %s: Absent", leaver)
	}
	if len(res.Next.Endpoints) != len(inForce.Endpoints)-1 {
		t.Fatalf("next has %d endpoints, want %d", len(res.Next.Endpoints), len(inForce.Endpoints)-1)
	}
	by := map[string]EndpointTemplate{}
	for _, n := range res.Next.Endpoints {
		by[n.Sender] = n
	}
	if _, ok := by[leaver]; ok {
		t.Errorf("%s still has a template", leaver)
	}
	for _, old := range inForce.Endpoints {
		if old.Sender == leaver {
			continue
		}
		n, ok := by[old.Sender]
		if !ok {
			t.Errorf("%s lost its template", old.Sender)
		} else if encEndpoint(n) != encEndpoint(old) {
			t.Errorf("template of %s changed:\n old %+v\n new %+v", old.Sender, old.Permissions, n.Permissions)
		}
	}
	return res
}

func TestEndpointLeave(t *testing.T) {
	r := func(from, to string, vs ...Verb) FileRule {
		return FileRule{Verbs: vs, From: from, To: to, Effect: Allow}
	}
	exc := func(from, to string) FileException { return FileException{From: from, To: to, Effect: ExceptionAllow} }
	eps := []string{"acme.dev.alice", "acme.dev.carol", "acme.ops.bob", "acme.qa.dan"}
	t.Run("plain leave", func(t *testing.T) {
		leaveCase(t, GroupFile{Owner: "acme", Rules: []FileRule{r("dev", "ops", Mail)}}, eps, "acme.dev.carol")
	})
	t.Run("last endpoint of a group", func(t *testing.T) {
		g := GroupFile{Owner: "acme", Rules: []FileRule{r("dev", "ops", Mail), r("ops", "qa", Mail, Prompt), r("qa", "dev", Mail)}}
		leaveCase(t, g, eps, "acme.qa.dan")
		leaveCase(t, g, eps, "acme.ops.bob")
	})
	t.Run("star from rule", func(t *testing.T) {
		g := GroupFile{Owner: "acme", Rules: []FileRule{r("*", "ops", Mail)}}
		res := leaveCase(t, g, eps, "acme.qa.dan")
		for _, rl := range res.ListSet.Rules {
			if rl.From == "acme.qa" {
				t.Errorf("group line of the leaver's group remains: %+v", rl)
			}
		}
	})
	t.Run("exception naming the leaver", func(t *testing.T) {
		g := GroupFile{Owner: "acme", Rules: []FileRule{r("dev", "ops", Mail)},
			Exceptions: []FileException{exc("acme.dev.alice", "acme.qa.dan"), exc("acme.qa.dan", "acme.ops.bob")}}
		leaveCase(t, g, eps, "acme.qa.dan")
	})
	t.Run("wrong inForce", func(t *testing.T) {
		g := GroupFile{Owner: "acme", Rules: []FileRule{r("dev", "ops", Mail)}}
		other := GroupFile{Owner: "acme", Rules: []FileRule{r("*", "*", Mail)}}
		ls, err := Lower(other, eps)
		if err != nil {
			t.Fatal(err)
		}
		inForce, err := Compile(ls)
		if err != nil {
			t.Fatal(err)
		}
		_, err = EndpointLeave(g, eps, "acme.dev.carol", inForce)
		var tce *TemplateChangeError
		if !errors.As(err, &tce) {
			t.Fatalf("err = %v, want *TemplateChangeError", err)
		}
		if slices.Contains(tce.Endpoints, "acme.dev.carol") || !slices.IsSorted(tce.Endpoints) || len(tce.Endpoints) == 0 {
			t.Errorf("named %v", tce.Endpoints)
		}
	})
	t.Run("absent", func(t *testing.T) {
		g := GroupFile{Owner: "acme", Rules: []FileRule{r("dev", "ops", Mail)}}
		ls, err := Lower(g, eps)
		if err != nil {
			t.Fatal(err)
		}
		inForce, err := Compile(ls)
		if err != nil {
			t.Fatal(err)
		}
		res, err := EndpointLeave(g, eps, "acme.dev.zed", inForce)
		if err != nil || !res.Absent {
			t.Fatalf("absent %v err %v", res.Absent, err)
		}
		if len(res.Next.Endpoints) != len(inForce.Endpoints) {
			t.Error("list set changed for an absent sender")
		}
		for i, n := range res.Next.Endpoints {
			if encEndpoint(n) != encEndpoint(inForce.Endpoints[i]) {
				t.Errorf("template of %s changed", n.Sender)
			}
		}
	})
	t.Run("bad and foreign sender", func(t *testing.T) {
		g := GroupFile{Owner: "acme"}
		for _, s := range []string{"acme.dev", "zed.dev.carol"} {
			if _, err := EndpointLeave(g, eps, s, nil); err == nil {
				t.Errorf("%q: want an error", s)
			}
		}
	})
}
