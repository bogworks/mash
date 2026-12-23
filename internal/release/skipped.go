package release

import "strings"

// ParseSkipped reads the body of docs/skipped-releases.txt, the tags that were never published, one `vX.Y.Z reason` per
// line (# comments allowed). skipped holds the tags recorded with a reason; noReason holds the tags whose line has none,
// in file order: those do not count as skipped.
func ParseSkipped(body string) (skipped map[string]bool, noReason []string) {
	skipped = map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) < 2 {
			noReason = append(noReason, f[0])
			continue
		}
		skipped[f[0]] = true
	}
	return skipped, noReason
}
