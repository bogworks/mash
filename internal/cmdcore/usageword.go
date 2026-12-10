package cmdcore

import (
	"regexp"
	"strings"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
)

// secretShaped matches what a person may have pasted into the wrong place: an NKey seed, a JWT, a URL with a user.
var secretShaped = regexp.MustCompile(`^S[A-Z]{3}[A-Z0-9]{20,}|^eyJ|://[^/]*@`)

// shown is a word as a usage error names it: through config.Clean, cut at 40 characters.
func shown(s string) string {
	s = config.Clean(s)
	if r := []rune(s); len(r) > 40 {
		return string(r[:40]) + "..."
	}
	return s
}

// UnknownWord is the usage error for a word the person typed that is not an argument or a command (ADR 0242): it is
// named through config.Clean and cut at 40 characters, and not named at all when it is longer than that or looks like
// a secret. The caller adds the hint.
func UnknownWord(kind, w string) *cliframe.Error {
	if len([]rune(w)) > 40 || secretShaped.MatchString(w) {
		return cliframe.Usagef("unknown %s", kind)
	}
	return cliframe.Usagef("unknown %s %q", kind, shown(w))
}

// UnknownFlag is the usage error for a flag that does not exist: its name only, never a value after `=`, cut at 40
// characters. The caller adds the hint.
func UnknownFlag(a string) *cliframe.Error {
	name, _, _ := strings.Cut(a, "=")
	return cliframe.Usagef("unknown flag %s", shown(name))
}

// UnexpectedArgument is the usage error for a stray argument of a command, with the help of that command as its hint.
func UnexpectedArgument(a, hint string) *cliframe.Error {
	w := "argument"
	if len([]rune(a)) > 40 || secretShaped.MatchString(a) {
		return cliframe.Usagef("unexpected %s", w).WithHint(hint)
	}
	return cliframe.Usagef("unexpected %s %q", w, shown(a)).WithHint(hint)
}
