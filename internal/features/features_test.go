package features

import (
	"reflect"
	"strings"
	"testing"
)

func names(s Set) []string {
	var n []string
	for _, o := range s.On {
		n = append(n, o.Name+"@"+o.Source)
	}
	return n
}

func TestPrecedenceHighestSourceWins(t *testing.T) {
	for _, c := range []struct {
		name  string
		flag  []string
		env   string
		file  []string
		want  []string
		known bool
	}{
		{"flag", []string{"events"}, "", nil, []string{"events@flag:--feature"}, true},
		{"env", nil, "events", nil, []string{"events@MASH_FEATURES"}, true},
		{"file", nil, "", []string{"events"}, []string{"events@config.json"}, true},
		{"flag over env and file", []string{"events"}, "events", []string{"events"}, []string{"events@flag:--feature"}, true},
		{"env over file", nil, "events", []string{"events"}, []string{"events@MASH_FEATURES"}, true},
		{"none", nil, "", nil, nil, true},
	} {
		if got := names(Resolve(c.flag, c.env, c.file)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestListsAreNotMerged(t *testing.T) {
	// the flag sets only an unknown name: it supplies the whole list, so the env and file "events" are not used
	s := Resolve([]string{"nope"}, "events", []string{"events"})
	if len(s.On) != 0 || !reflect.DeepEqual(s.Unknown, []string{"nope"}) {
		t.Fatalf("%+v", s)
	}
	s = Resolve(nil, "nope", []string{"events"})
	if s.Has("events") || len(s.On) != 0 {
		t.Fatalf("env list replaces the file's: %+v", s)
	}
}

func TestEmptyHigherSourceCountsAsNotSet(t *testing.T) {
	for _, s := range []Set{
		Resolve([]string{"", "  "}, "events", nil),
		Resolve(nil, " , ,", []string{"events"}),
	} {
		if len(s.On) != 1 || s.On[0].Name != "events" || s.On[0].Source == SourceFlag {
			t.Fatalf("%+v", s)
		}
	}
	if s := Resolve([]string{""}, "", nil); len(s.On) != 0 || len(s.Unknown) != 0 {
		t.Fatalf("%+v", s)
	}
	if s := Resolve(nil, "", []string{"events"}); s.On[0].Source != SourceFile {
		t.Fatalf("%+v", s)
	}
	if s := Resolve(nil, " ,, ", []string{"events"}); s.On[0].Source != SourceFile {
		t.Fatalf("an env of only empty entries is not set: %+v", s)
	}
}

func TestUnknownNamesAreDroppedAndReported(t *testing.T) {
	s := Resolve(nil, "foo, events ,bar,foo", nil)
	if !s.Has("events") || s.Has("foo") || len(s.On) != 1 {
		t.Fatalf("%+v", s)
	}
	if !reflect.DeepEqual(s.Unknown, []string{"foo", "bar"}) {
		t.Fatalf("unknown %v", s.Unknown)
	}
}

func TestTrimAndDedupe(t *testing.T) {
	s := Resolve([]string{" events", "events ", "events"}, "", nil)
	if len(s.On) != 1 || s.On[0].Name != "events" {
		t.Fatalf("%+v", s)
	}
	if s := Resolve(nil, "events,,events", nil); len(s.On) != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestOnIsSorted(t *testing.T) {
	saved := Known
	defer func() { Known = saved }()
	Known = []string{"zeta", "alpha", "mid"}
	s := Resolve([]string{"zeta", "mid", "alpha"}, "", nil)
	var got []string
	for _, o := range s.On {
		got = append(got, o.Name)
	}
	if !reflect.DeepEqual(got, []string{"alpha", "mid", "zeta"}) {
		t.Fatalf("%v", got)
	}
}

func TestTextAndWarning(t *testing.T) {
	if Text(nil) != "" {
		t.Fatal("nothing when none is on")
	}
	on := []On{{"events", "MASH_FEATURES"}, {"other", "config.json"}}
	if got := Text(on); got != "features: events (MASH_FEATURES), other (config.json)" {
		t.Fatal(got)
	}
	if got := Warning("foo"); got != `warning: unknown feature "foo"; known: events` {
		t.Fatal(got)
	}
}

// policy is a known name that no warning lists: it is on for whoever is told its name, and nothing else says it exists
// until it is released (ADR 0214).
func TestPolicyIsKnownButUnlisted(t *testing.T) {
	s := Resolve(nil, "policy,nope", nil)
	if !s.Has("policy") || len(s.Unknown) != 1 || s.Unknown[0] != "nope" {
		t.Errorf("%+v", s)
	}
	if got := Warning("nope"); strings.Contains(got, "policy") {
		t.Errorf("the warning lists policy: %q", got)
	}
}
