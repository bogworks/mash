package cliframe

import (
	"strings"
	"testing"
)

func TestBlockPadsToLongestLabelPlusOne(t *testing.T) {
	got := Block(Row{Label: "to", Value: "a"}, Row{Label: "urgent", Value: "no"})
	if want := "to:     a\nurgent: no"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := Block(Row{Label: "Join file", Value: "x"}); got != "Join file: x" {
		t.Fatalf("one row: %q", got)
	}
	if got := Block(); got != "" {
		t.Fatalf("empty: %q", got)
	}
}

func TestBlockLongPathWithSpacesStaysWhole(t *testing.T) {
	p := "/home/alice/My Documents/" + strings.Repeat("a-long-folder/", 6) + "creds file.json"
	got := Block(Row{Label: "Credentials", Value: p})
	if want := "Credentials:\n  " + p; got != want {
		t.Errorf("Block = %q, want %q", got, want)
	}
}

func TestBlockCountsCells(t *testing.T) {
	v := strings.Repeat("東", 20) + " " + strings.Repeat("🙂", 20) // 41 characters, 81 cells
	if got, want := Block(Row{Label: "role", Value: v}), "role:\n  "+strings.Repeat("東", 20)+"\n  "+strings.Repeat("🙂", 20); got != want {
		t.Errorf("value: %q, want %q", got, want)
	}
	if got, want := Block(Row{Label: "東京", Value: "a"}, Row{Label: "to", Value: "b"}), "東京: a\nto:   b"; got != want {
		t.Errorf("labels: %q, want %q", got, want)
	}
}

// A relative file name is printed as it is, however long: a double space in it is part of the name.
func TestBlockKeepsARelativeFileNameWhole(t *testing.T) {
	name := strings.Repeat("join  file ", 8) + "a.creds"
	if got, want := Block(Row{Label: "Join file", Value: name, Path: true}), "Join file:\n  "+name; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
