package cmdcore

import (
	"github.com/bogworks/mash/internal/echo"
	"strings"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
)

// shown is a word as a usage error names it: through config.Clean, cut at 40 characters.
func shown(s string) string {
	s = config.Clean(s)
	if r := []rune(s); len(r) > 40 {
		return string(r[:40]) + "..."
	}
	return s
}

// Echo is a typed word or value as a usage error may name it, through config.Clean. ok is false when it must not be
// named at all: the rule is echo.OK, the one rule of both tools.
func Echo(w string) (string, bool) {
	if !echo.OK(w) {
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

// UnknownFlag is the usage error for a flag that does not exist: its name only, never a value after `=`, and only as
// Echo allows. Pass the whole word: with an "@" after the "=", a name with a ":" is the start of a password. The
// caller adds the hint.
func UnknownFlag(a string) *cliframe.Error {
	name, _, valued := strings.Cut(a, "=")
	if valued && name == "--json" { // it exists (ADR 0250): the same words as mashctl's
		return cliframe.Usagef("--json takes no value")
	}
	v, ok := Echo(name)
	if !ok || strings.Contains(name, ":") && strings.Contains(a, "@") {
		return cliframe.Usagef("unknown flag")
	}
	return cliframe.Usagef("unknown flag %s", v)
}

// UnexpectedArgument is the usage error for a stray argument of a command, with the help of that command as its hint.
func UnexpectedArgument(a, hint string) *cliframe.Error {
	if v, ok := Echo(a); ok {
		return cliframe.Usagef("unexpected argument %q", v).WithHint(hint)
	}
	return cliframe.Usagef("unexpected argument").WithHint(hint)
}
