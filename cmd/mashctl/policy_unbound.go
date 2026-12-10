//go:build policy

package main

import (
	"fmt"

	"github.com/bogworks/mash/internal/config"
)

// unboundShown is how many unbound endpoints the warning lists without --detail.
const unboundShown = 10

// unboundWarning is the warning of REQ-010 (#2307) for the endpoints a policy does not bind: the headline, the names one
// per line, and the hint. With prefix the headline starts with "warning: " (a line for stderr); without it, it is the
// text after that word, as plan keeps its warnings. It is empty for no endpoint.
func unboundWarning(names []string, detail, prefix bool) []string {
	n := len(names)
	if n == 0 {
		return nil
	}
	head := fmt.Sprintf("%d endpoints issued before this policy are not bound by it", n)
	if n == 1 {
		head = "1 endpoint issued before this policy is not bound by it"
	}
	if prefix {
		head = "warning: " + head
	}
	out := []string{wrapLine(head)}
	shown := names
	if !detail && n > unboundShown {
		shown = names[:unboundShown]
	}
	for _, s := range shown {
		out = append(out, wrapLine("  "+config.Clean(s)))
	}
	if len(shown) < n {
		out = append(out, fmt.Sprintf("  and %d more", n-len(shown)))
	}
	return append(out, "hint: mashctl endpoint reissue "+config.Clean(names[0]))
}
