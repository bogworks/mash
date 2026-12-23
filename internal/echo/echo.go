// Package echo is the one rule for naming, in a message, a word a person typed or a setting they wrote. What it
// hides is a secret pasted into the wrong place: an NKey seed, a JWT, or a user (and password) before a host.
package echo

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Max is the longest word, in runes, that a message names.
const Max = 40

// Hidden stands in a message for a word that is not named.
const Hidden = "(value not shown)"

// keyShaped is an NKey seed or a JWT, at the start of a word (after any dashes) or of a part of it.
var keyShaped = regexp.MustCompile(`(^\s*-*|[=,:/\s"'])(S[A-Z]{3}[A-Z0-9]{20,}|eyJ)`)

// userBeforeHost is "user:password@..." or "scheme://user@...". A path that only holds an "@" is neither.
var userBeforeHost = regexp.MustCompile(`^[^/]*:[^/]*@|://[^/]*@`)

// OK reports whether a word may be named: at most Max runes, not shaped like a key, and with no "@".
func OK(w string) bool {
	return utf8.RuneCountInString(w) <= Max && !keyShaped.MatchString(w) && !strings.Contains(w, "@")
}

// Quote is w quoted, or Hidden when it may not be named.
func Quote(w string) string {
	if !OK(w) {
		return Hidden
	}
	return strconv.Quote(w)
}

// Path is for a file path or a server address, which may rightly be long or hold an "@": it is w, or Hidden when w is
// shaped like a key or has a user before a host.
func Path(w string) string {
	if keyShaped.MatchString(w) || userBeforeHost.MatchString(w) {
		return Hidden
	}
	return w
}

// PathError is the text of err with path in it replaced by Path(path).
func PathError(path string, err error) string {
	if err == nil {
		return ""
	}
	if path == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), path, Path(path))
}
