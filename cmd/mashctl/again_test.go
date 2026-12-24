package main

import (
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cliframe"
)

// A password with a comma reaches runAgain as two entries, from one --server value or from two flags alike.
func TestRunAgainHidesASplitPassword(t *testing.T) {
	g := cliframe.Global{Servers: []string{"nats://bob:PA", "SS@host:4222"}}
	for _, command := range []string{"mashctl endpoint delete o.g.b", "mashctl endpoint reissue o.g.b"} {
		for _, jsonOut := range []bool{false, true} {
			got := strings.Join(runAgain(g, jsonOut, command), " ")
			want := command + " --server URL"
			if jsonOut {
				want += " --json"
			}
			if got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		}
	}
}

// A value that escaping changes would name something else when the command is run.
func TestAgainWordDoesNotPrintAChangedValue(t *testing.T) {
	if got := againWord("a\tb.join", "PATH"); got != "PATH" {
		t.Errorf("got %q", got)
	}
}
