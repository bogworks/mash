package release

import (
	"maps"
	"slices"
	"testing"
)

// A tag counts as skipped only with a reason; comments and blank lines record nothing.
func TestParseSkipped(t *testing.T) {
	t.Parallel()
	skipped, noReason := ParseSkipped("# v0.1.0 a comment\n\nv0.2.8 never published\r\nv0.2.9\n  v0.6.3\tits changes ship in v0.6.4\n  # indented\nv0.7.0   \n")
	if want := map[string]bool{"v0.2.8": true, "v0.6.3": true}; !maps.Equal(skipped, want) {
		t.Errorf("skipped = %v, want %v", skipped, want)
	}
	if want := []string{"v0.2.9", "v0.7.0"}; !slices.Equal(noReason, want) {
		t.Errorf("noReason = %v, want %v", noReason, want)
	}
	if skipped, noReason := ParseSkipped(""); len(skipped) != 0 || len(noReason) != 0 {
		t.Errorf("empty body: skipped = %v, noReason = %v", skipped, noReason)
	}
}
