package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cliframe"
)

// A stop after the record was written says that the record remains, in either form of stop.
func TestNoteRecorded(t *testing.T) {
	const want = "issue record of the new key remains"
	bare := &epBare{lines: []string{"not applied: x; nothing was changed"}, hint: "h"}
	got := noteRecorded(bare).(*epBare)
	if !strings.Contains(strings.Join(got.lines, "\n"), want) || got.hint != "h" || !slices.Equal(bare.lines, []string{"not applied: x; nothing was changed"}) {
		t.Errorf("%q %q", got.lines, bare.lines)
	}
	if got.lines[0] != "not applied: x; nothing was pushed" {
		t.Errorf("%q", got.lines)
	}
	e := noteRecorded(cliframe.Failf("x: refused; nothing was changed").WithHint("h"))
	if !strings.Contains(e.Error(), want) || strings.Contains(e.Error(), "nothing was changed") {
		t.Errorf("%v", e)
	}
}
