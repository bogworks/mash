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

// Echo is a typed word or value as a usage error may name it, through config.Clean. ok is false when it must not be
// named at all: longer than 40 characters, shaped like a secret, or with a user before a host (with a scheme or not).
// It is the one rule of both tools.
func Echo(w string) (string, bool) {
	if len([]rune(w)) > 40 || secretShaped.MatchString(w) || config.HasUserinfo(w) {
		return "", false
	}
	return shown(w), true
}

// UnknownWord is the usage error for a word the person typed that is not an argument or a command (ADR 0242): it is
// named only as Echo allows. The caller adds the hint.
func UnknownWord(kind, w string) *cliframe.Error {
	if v, ok := Echo(w); ok {
		return cliframe.Usagef("unknown %s %q", kind, v)
	}
	return cliframe.Usagef("unknown %s", kind)
}

// UnknownFlag is the usage error for a flag that does not exist: its name only, never a value after `=`, cut at 40
// characters. The caller adds the hint.
func UnknownFlag(a string) *cliframe.Error {
	name, _, _ := strings.Cut(a, "=")
	return cliframe.Usagef("unknown flag %s", shown(name))
}

// UnexpectedArgument is the usage error for a stray argument of a command, with the help of that command as its hint.
func UnexpectedArgument(a, hint string) *cliframe.Error {
	if v, ok := Echo(a); ok {
		return cliframe.Usagef("unexpected argument %q", v).WithHint(hint)
	}
	return cliframe.Usagef("unexpected argument").WithHint(hint)
}
