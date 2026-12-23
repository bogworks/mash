//go:build policy

package main

import (
	"strings"
	"testing"
)

// wrapLine measures terminal cells, not bytes: a row of two-byte letters that fits is left alone.
func TestPolicyWrapLineCountsCells(t *testing.T) {
	fits := "  " + strings.Repeat("é ", 30) + "end"
	if got := wrapLine(fits); got != fits {
		t.Errorf("a line that fits was broken: %q", got)
	}
	long := "  " + strings.Repeat("é ", 60) + "end"
	for _, l := range strings.Split(wrapLine(long), "\n") {
		if n := len([]rune(l)); n > showWidth {
			t.Errorf("%d cells: %q", n, l)
		}
	}
}

// Wide letters take two cells each, and a byte that is no letter takes its one byte.
func TestPolicyWrapLineWideAndInvalid(t *testing.T) {
	word := strings.Repeat("東", 10) // 20 cells
	got := wrapLine("  " + strings.Join([]string{word, word, word, word, word}, " "))
	want := "  " + word + " " + word + " " + word + "\n    " + word + " " + word
	if got != want {
		t.Errorf("wide: %q, want %q", got, want)
	}
	bad := strings.Repeat("a ", 39) + "b\xff\xfe"
	if got := wrapLine(bad); strings.ReplaceAll(got, "\n    ", " ") != bad {
		t.Errorf("invalid bytes: %q", got)
	}
}
