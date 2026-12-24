package cliframe

import (
	"bytes"
	"strings"
	"testing"
)

// A "; " inside a shell-quoted word does not make a command prose: it is printed on one line, to paste.
func TestReportFoldKeepsACommandWithASemicolonInAPathWhole(t *testing.T) {
	long := strings.Repeat("d", 60)
	for _, hint := range []string{
		"mashctl endpoint delete o.g.b --config-dir '/c/a; " + long + "'",
		"mashctl endpoint delete o.g.b --config-dir='-a; " + long + "'",
		`mashctl endpoint delete o.g.b --config-dir '/c/it'\''s; ` + long + `'`,
	} {
		var out, errb bytes.Buffer
		ReportFold(&out, &errb, Failf("no").WithHint(hint), false)
		if want := "error: no\nhint: " + hint + "\n"; errb.String() != want {
			t.Errorf("got %q, want %q", errb.String(), want)
		}
	}
	for _, hint := range []string{
		"take the user and password out; each address is tls://host:4222",
		"mashctl's users are old; run: mashctl doctor",
		"set 'a b' first; then run it",
	} {
		if !ProseHint(hint) {
			t.Errorf("not prose: %q", hint)
		}
	}
}
