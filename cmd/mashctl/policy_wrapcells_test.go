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
