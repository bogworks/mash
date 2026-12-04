package policycutoff

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policylookback"
	"github.com/bogworks/mash/internal/sap"
)

var endpoints = []string{"acme.dev.bob", "acme.dev.carol", "acme.ops.alice"}

func addr(owner, group, inst string) sap.Address {
	return sap.Address{Owner: owner, Group: group, Instance: inst}
}

var (
	bob   = addr("acme", "dev", "bob")
	carol = addr("acme", "dev", "carol")
	alice = addr("acme", "ops", "alice")
)

func compile(t *testing.T, g listset.GroupFile) (listset.ListSet, *listset.CompiledEndpoints) {
	t.Helper()
	g.Schema = listset.GroupsSchema
	g.Owner = "acme"
	ls, err := listset.Lower(g, endpoints)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	c, err := listset.CompileEndpoints(ls)
	if err != nil {
		t.Fatalf("CompileEndpoints: %v", err)
	}
	return ls, c
}

var statusRule = listset.FileRule{Verbs: []listset.Verb{listset.Status, listset.Heartbeat}, From: "*", To: "*"}

func pair(from, to sap.Address, n int) policylookback.Pair {
	return policylookback.Pair{From: from, To: to, Count: n, Newest: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
}

func TestCompute(t *testing.T) {
	noRule := listset.GroupFile{Rules: []listset.FileRule{statusRule}}
	devOps := listset.GroupFile{Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail, listset.Prompt}, From: "dev", To: "ops"}, statusRule}}
	denied := listset.GroupFile{
		Rules:      devOps.Rules,
		Exceptions: []listset.FileException{{From: "acme.dev.bob", To: "acme.ops.alice", Effect: listset.ExceptionDeny}},
	}
	tests := []struct {
		name  string
		file  listset.GroupFile
		pairs []policylookback.Pair
		want  []string // "from>to|reason"
	}{
		{"cut: no rule", noRule, []policylookback.Pair{pair(bob, alice, 9)}, []string{"acme.dev.bob>acme.ops.alice|no rule lets dev mail ops"}},
		{"kept: rule dev to ops", devOps, []policylookback.Pair{pair(bob, alice, 9)}, nil},
		{"cut: deny exception", denied, []policylookback.Pair{pair(bob, alice, 2)}, []string{"acme.dev.bob>acme.ops.alice|a deny exception stops it"}},
		{"cut: same group closed", noRule, []policylookback.Pair{pair(bob, carol, 1)}, []string{"acme.dev.bob>acme.dev.carol|group dev keeps mail closed"}},
		{"sender with no template skipped", noRule, []policylookback.Pair{pair(addr("acme", "dev", "zed"), alice, 3)}, nil},
		{"sorted by from then to", noRule,
			[]policylookback.Pair{pair(alice, carol, 1), pair(bob, carol, 1), pair(bob, alice, 1), pair(alice, bob, 1)},
			[]string{
				"acme.dev.bob>acme.dev.carol|group dev keeps mail closed",
				"acme.dev.bob>acme.ops.alice|no rule lets dev mail ops",
				"acme.ops.alice>acme.dev.bob|no rule lets ops mail dev",
				"acme.ops.alice>acme.dev.carol|no rule lets ops mail dev",
			}},
		{"empty look-back", noRule, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ls, c := compile(t, tt.file)
			cuts, err := Compute(ls, c, policylookback.Result{Pairs: tt.pairs})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range cuts {
				got = append(got, c.From.String()+">"+c.To.String()+"|"+c.Reason)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestComputeCarriesCountAndNewest(t *testing.T) {
	ls, c := compile(t, listset.GroupFile{Rules: []listset.FileRule{statusRule}})
	p := pair(bob, alice, 9)
	cuts, err := Compute(ls, c, policylookback.Result{Pairs: []policylookback.Pair{p}, Foreign: 4})
	if err != nil || len(cuts) != 1 {
		t.Fatalf("cuts %v err %v", cuts, err)
	}
	if cuts[0].Count != 9 || !cuts[0].Newest.Equal(p.Newest) {
		t.Errorf("got %+v", cuts[0])
	}
}

func TestLines(t *testing.T) {
	tests := []struct {
		name string
		cuts []Cut
		want []string
	}{
		{"none", nil, nil},
		{"plural", []Cut{{From: bob, To: alice, Count: 9, Reason: "no rule lets dev mail ops"}},
			[]string{"acme.dev.bob -> acme.ops.alice    9 messages; no rule lets dev mail ops"}},
		{"singular and aligned", []Cut{
			{From: bob, To: alice, Count: 1, Reason: "r1"},
			{From: bob, To: carol, Count: 12, Reason: "r2"},
		}, []string{
			"acme.dev.bob -> acme.ops.alice    1 message; r1",
			"acme.dev.bob -> acme.dev.carol    12 messages; r2",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Lines(tt.cuts)
			if len(got) == 0 && len(tt.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestIncompleteWarnings(t *testing.T) {
	boom := errors.New("secret detail")
	tests := []struct {
		name string
		look policylookback.Result
		want []string
	}{
		{"complete", policylookback.Result{}, nil},
		{"unreadable", policylookback.Result{Unreadable: []policylookback.Unreadable{{Address: alice, Err: boom}}},
			[]string{"warning: look-back incomplete: could not read mailbox acme.ops.alice"}},
		{"unreadable in order and capped", policylookback.Result{
			Unreadable: []policylookback.Unreadable{{Address: bob, Err: boom}, {Address: alice, Err: boom}}, Capped: true},
			[]string{
				"warning: look-back incomplete: could not read mailbox acme.dev.bob",
				"warning: look-back incomplete: could not read mailbox acme.ops.alice",
				"warning: look-back incomplete: a mailbox held more stored mail than was read; the pairs shown are a floor",
			}},
		{"capped only", policylookback.Result{Capped: true},
			[]string{"warning: look-back incomplete: a mailbox held more stored mail than was read; the pairs shown are a floor"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IncompleteWarnings(tt.look)
			if len(got) == 0 && len(tt.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
