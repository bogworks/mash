package main

import (
	"strings"
	"testing"
)

// The pre-tag check() validates the signed-from record itself: below 0.6.0 with no --receipts nothing else reads it.
func TestCheck_validatesSignedFromBelowTheSwitchWithoutReceipts(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, body, want string }{
		{"malformed", "v0.0.1\nsigned-from 0.6.2\n", "docs/release-cutover"},
		{"below the cutover", "v0.0.1\nsigned-from v0.0.0\n", "docs/release-cutover"},
		{"valid", "v0.0.1\nsigned-from v0.6.2\n", ""},
		{"none", "v0.0.1\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			commitExtra(t, f, map[string]string{cutoverFile: c.body})
			err := f.check()
			out := f.o.Out.(interface{ String() string }).String()
			if c.want != "" {
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("err = %v, want one naming %q", err, c.want)
				}
				return
			}
			if strings.Contains(out, "FAIL  the signed-from record") {
				t.Fatalf("failed on the record:\n%s", out)
			}
		})
	}
}
