package mailmode

import (
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		in   string
		want Cmd
		err  string // a part of the error text; empty means none
	}{
		{in: "", want: Cmd{Verb: Nothing}},
		{in: "   ", want: Cmd{Verb: Nothing}},
		{in: "h", want: Cmd{Verb: Headers}},
		{in: "38", want: Cmd{Verb: Type, List: []int{38}}},
		{in: "t 38", want: Cmd{Verb: Type, List: []int{38}}},
		{in: "2-4", want: Cmd{Verb: Type, List: []int{2, 3, 4}}},
		{in: "t 2 5 7-8", want: Cmd{Verb: Type, List: []int{2, 5, 7, 8}}},
		{in: "t", want: Cmd{Verb: Type}},
		{in: "n", want: Cmd{Verb: Next}},
		{in: "r", want: Cmd{Verb: Reply}},
		{in: "r 38", want: Cmd{Verb: Reply, List: []int{38}}},
		{in: "R 38", want: Cmd{Verb: Reply, List: []int{38}}},
		{in: "r 1 2", err: "one message at a time"},
		{in: "m acme.dev.bob", want: Cmd{Verb: Mail, Arg: "acme.dev.bob"}},
		{in: "m", err: "m needs one address"},
		{in: "m a b", err: "m needs one address"},
		{in: "q", want: Cmd{Verb: Quit}},
		{in: "x", want: Cmd{Verb: Quit}},
		{in: "?", want: Cmd{Verb: Help}},
		{in: "help", want: Cmd{Verb: Help}},
		{in: "z", err: `unknown command "z" (type ? for help)`},
		{in: "d 3", err: `unknown command "d" (type ? for help)`},
		{in: "t x", err: `"x" is not a message number`},
		{in: "4-2", err: "lower number goes first"},
		{in: "2-", err: `"2-" is not a message number`},
		{in: "0", err: `"0" is not a message number`},
		{in: "1-1000", err: "at most 100 messages"},
		{in: "99999999999999999999", err: "is not a message number"},
	}
	for _, tc := range tests {
		got, err := Parse(tc.in)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("Parse(%q) error = %v, want one with %q", tc.in, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("Parse(%q): %v", tc.in, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Parse(%q) = %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

func TestParseUnknownIsTheContractsLine(t *testing.T) {
	_, err := Parse("z")
	if got := "? " + err.Error(); got != `? unknown command "z" (type ? for help)` {
		t.Errorf("got %q", got)
	}
}

func TestParseListOmittedIsEmpty(t *testing.T) {
	l, err := ParseList("")
	if err != nil || len(l) != 0 {
		t.Errorf("ParseList(\"\") = %v, %v", l, err)
	}
}
