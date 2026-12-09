package cliframe

import (
	"strings"
	"testing"
)

func TestBlockPadsToLongestLabelPlusOne(t *testing.T) {
	got := Block(Row{"to", "a"}, Row{"urgent", "no"})
	if want := "to:     a\nurgent: no"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := Block(Row{"Join file", "x"}); got != "Join file: x" {
		t.Fatalf("one row: %q", got)
	}
	if got := Block(); got != "" {
		t.Fatalf("empty: %q", got)
	}
}

func TestBlockLongPathWithSpacesStaysWhole(t *testing.T) {
	p := "/home/alice/My Documents/" + strings.Repeat("a-long-folder/", 6) + "creds file.json"
	got := Block(Row{"Credentials", p})
	if want := "Credentials:\n  " + p; got != want {
		t.Errorf("Block = %q, want %q", got, want)
	}
}
