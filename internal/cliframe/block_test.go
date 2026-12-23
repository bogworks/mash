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

func TestBlockCountsCells(t *testing.T) {
	v := strings.Repeat("東", 20) + " " + strings.Repeat("🙂", 20) // 41 characters, 81 cells
	if got, want := Block(Row{"role", v}), "role:\n  "+strings.Repeat("東", 20)+"\n  "+strings.Repeat("🙂", 20); got != want {
		t.Errorf("value: %q, want %q", got, want)
	}
	if got, want := Block(Row{"東京", "a"}, Row{"to", "b"}), "東京: a\nto:   b"; got != want {
		t.Errorf("labels: %q, want %q", got, want)
	}
}
