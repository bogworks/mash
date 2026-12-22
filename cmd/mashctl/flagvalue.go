package main

import (
	"fmt"
	"strings"
)

// flagValue reads the value of the value-taking flag name at args[*i]. With the inline form (--flag=VALUE, inline and
// hasInline from strings.Cut) the value is taken as written, so --note=-x gives "-x". Otherwise the value is the next
// argument, and *i moves onto it. The next argument may not start with '-' (a bare "-" is allowed, it means stdin),
// because a flag left without its value would otherwise swallow the next flag: `--note --help` would set the note to
// "--help". The error is a usage error without the verb prefix; the caller adds that.
func flagValue(args []string, i *int, name, inline string, hasInline bool) (string, error) {
	if hasInline {
		if inline == "" {
			return "", fmt.Errorf("%s needs a value", name)
		}
		return inline, nil
	}
	if *i+1 >= len(args) || args[*i+1] == "" {
		return "", fmt.Errorf("%s needs a value", name)
	}
	next := args[*i+1]
	if next != "-" && strings.HasPrefix(next, "-") && !negativeNumber(next) {
		shown, _, _ := strings.Cut(next, "=") // never echo what follows an '=': it may be a secret
		if len(shown) > 32 {
			shown = shown[:32]
		}
		hint := "VALUE"
		if !strings.Contains(next, "=") && len(next) <= 32 {
			hint = next
		}
		return "", fmt.Errorf("%s needs a value; %q looks like a flag (write %s=%s to use it as the value)", name, shown, name, hint)
	}
	*i++
	return next, nil
}

// negativeNumber reports whether s is a minus sign and digits: a value that is a number, not a flag, so that the
// flag's own check says it is not valid (--limit -1) instead of "needs a value".
func negativeNumber(s string) bool {
	d := strings.TrimPrefix(s, "-")
	if d == "" || d == s {
		return false
	}
	for _, r := range d {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
