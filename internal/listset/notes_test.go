package listset

import (
	"slices"
	"strings"
	"testing"
)

// hasNote reports whether a note's entry starts with entry and its reason contains reason.
func hasNote(notes []Note, entry, reason string) bool {
	return slices.ContainsFunc(notes, func(n Note) bool {
		return strings.HasPrefix(n.Entry, entry) && strings.Contains(n.Reason, reason)
	})
}

func lowerNotes(t *testing.T, g GroupFile) []Note {
	t.Helper()
	_, notes, err := LowerWithNotes(g, acmeEndpoints)
	if err != nil {
		t.Fatalf("LowerWithNotes: %v", err)
	}
	return notes
}

func TestSummary(t *testing.T) {
	if got, want := Summary(0, 0, 2), "valid: 0 errors, 0 warnings, 2 notes"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := Summary(1, 2, 3), "valid: 1 errors, 2 warnings, 3 notes"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestLowerIsLowerWithNotes(t *testing.T) {
	g := acmeFile()
	g.Rules = append(g.Rules, g.Rules[0])
	a, err := Lower(g, acmeEndpoints)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := LowerWithNotes(g, acmeEndpoints)
	if err != nil || !slices.EqualFunc(a.Rules, b.Rules, func(x, y GroupRule) bool {
		return x.From == y.From && x.To == y.To && slices.Equal(x.Verbs, y.Verbs) && x.Effect == y.Effect
	}) {
		t.Errorf("Lower and LowerWithNotes differ: %v", err)
	}
}

// (a) The close rule wins over an allow exception for status and heartbeat, and only when it really closes a verb.
func TestNoteCloseWins(t *testing.T) {
	g := acmeFile()
	g.Rules = append(g.Rules, FileRule{Verbs: []Verb{Heartbeat}, From: "ops", To: "dev", Effect: Close})
	g.Exceptions = []FileException{
		{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionAllow},
		{From: "acme.dev.carol", To: "acme.ops.alice", Effect: ExceptionAllow}, // no close for dev to ops
	}
	notes := lowerNotes(t, g)
	if !hasNote(notes, "exception 1", "close wins: the close rule on heartbeat still applies") {
		t.Errorf("no close-wins note: %+v", notes)
	}
	if hasNote(notes, "exception 2", "close wins") {
		t.Errorf("close-wins note without a close: %+v", notes)
	}
	// A close to "*" counts too.
	g.Rules = append(g.Rules, FileRule{Verbs: []Verb{Status}, From: "dev", To: "*", Effect: Close})
	if !hasNote(lowerNotes(t, g), "exception 2", "close rule on status") {
		t.Error("no note for a close to *")
	}
	// No close rule, no note.
	g = acmeFile()
	g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionAllow}}
	for _, n := range lowerNotes(t, g) {
		if strings.Contains(n.Reason, "close wins") {
			t.Errorf("unexpected %+v", n)
		}
	}
}

// (b) Allow and deny of one pair: deny wins (see also TestExceptionAllowAndDenySamePairDenyWins).
func TestNoteDenyWins(t *testing.T) {
	g := acmeFile()
	g.Exceptions = []FileException{
		{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny},
		{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionAllow},
	}
	if !hasNote(lowerNotes(t, g), "exception 2", "deny wins") {
		t.Error("no deny-wins note on the allow")
	}
}

// (c) Duplicates are notes and the second is ignored; a duplicate endpoint is still refused.
func TestNoteDuplicates(t *testing.T) {
	g := acmeFile()
	g.Rules = append(g.Rules, FileRule{Verbs: []Verb{Mail}, From: "ops", To: "dev"})
	g.Exceptions = []FileException{
		{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny},
		{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny},
	}
	ls, notes, err := LowerWithNotes(g, acmeEndpoints)
	if err != nil {
		t.Fatal(err)
	}
	if !hasNote(notes, "rule 3", "mail stated twice; the second is ignored") {
		t.Errorf("no rule duplicate note: %+v", notes)
	}
	if !hasNote(notes, "exception 2", "stated twice; the second is ignored") {
		t.Errorf("no exception duplicate note: %+v", notes)
	}
	for _, s := range ls.Senders {
		if s.Sender == "acme.ops.alice" && len(s.Deny) != 1 {
			t.Errorf("deny listed %v", s.Deny)
		}
	}
	if _, err := Lower(g, append(slices.Clone(acmeEndpoints), "acme.ops.bob")); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Errorf("duplicate endpoint: %v", err)
	}
}

// (d) A rule naming a group with no endpoint is a note; "*" is not a group.
func TestNoteGroupWithoutEndpoint(t *testing.T) {
	g := acmeFile()
	g.Rules = append(g.Rules, FileRule{Verbs: []Verb{Mail}, From: "qa", To: "dev"}, FileRule{Verbs: []Verb{Mail}, From: "ops", To: "ghost"})
	notes := lowerNotes(t, g)
	if !hasNote(notes, "rule 3", "group qa has no endpoint yet; the rule takes effect when one is created") {
		t.Errorf("no note for from: %+v", notes)
	}
	if !hasNote(notes, "rule 4", "group ghost has no endpoint yet; the rule takes effect when one is created") {
		t.Errorf("no note for to: %+v", notes)
	}
	for _, n := range notes {
		if strings.Contains(n.Reason, "group * ") || strings.Contains(n.Reason, "group dev ") || strings.Contains(n.Reason, "group ops ") {
			t.Errorf("unexpected %+v", n)
		}
	}
}

// (e) Detail notes: an allow of status or heartbeat, and a deny with nothing open between the pair.
func TestNoteDetailOnly(t *testing.T) {
	notes := lowerNotes(t, acmeFile()) // the status and heartbeat allow rule
	n := 0
	for _, x := range notes {
		if strings.Contains(x.Reason, "states the default and changes nothing") {
			n++
			if !x.Detail {
				t.Errorf("not detail: %+v", x)
			}
		}
	}
	if n != 2 {
		t.Errorf("want one note per verb, got %d: %+v", n, notes)
	}

	g := acmeFile()
	g.Exceptions = []FileException{
		{From: "acme.ops.bob", To: "acme.ops.alice", Effect: ExceptionDeny},   // closed inside ops: nothing to lose
		{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny}, // open by rule: loses mail, prompt
	}
	notes = lowerNotes(t, g)
	var got *Note
	for i, x := range notes {
		if x.Reason == reasonDenyNothing {
			if got != nil {
				t.Errorf("more than one: %+v", notes)
			}
			got = &notes[i]
		}
	}
	if got == nil || !got.Detail || !strings.HasPrefix(got.Entry, "exception 1") || got.Level != LevelNote {
		t.Errorf("deny-nothing note: %+v", notes)
	}
}
