package main

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/config"
)

// lk is the lookup tests pass when they inject only an env func: a variable is present iff it is not empty.
func lk(env func(string) string) config.Lookup { return config.LookupFromFunc(env) }

// runEnv is run with the lookup derived from env.
func runEnv(args []string, env func(string) string, stdout, stderr io.Writer) int {
	if !rawStderr && !slices.Contains(args, "policy") { // a message folds at 80 columns: most tests read its words, not where the lines fell (the policy tests read the lines)
		u := &unfoldWriter{w: stderr}
		defer u.flush()
		stderr = u
	}
	if !keepSkipWarning {
		stderr = skipWarningFilter{stderr}
	}
	return run(args, env, config.LookupFromFunc(env), stdout, stderr)
}

// keepSkipWarning lets a test see the line every command prints while MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION is set.
// The test servers here are plain, so every other test runs with the variable set and has the line filtered out of
// its stderr; the tests of the line itself set this.
var keepSkipWarning bool

// rawStderr keeps the folds in what a test reads from stderr: the width tests set it.
var rawStderr bool

// unfoldWriter holds what is written until the run ends, then writes it unfolded.
type unfoldWriter struct {
	w io.Writer
	b bytes.Buffer
}

func (u *unfoldWriter) Write(p []byte) (int, error) { return u.b.Write(p) }
func (u *unfoldWriter) flush()                      { io.WriteString(u.w, unfold(u.b.String())) }

type skipWarningFilter struct{ w io.Writer }

func (f skipWarningFilter) Write(b []byte) (int, error) {
	if string(b) == config.SkipEncryptionWarning+"\n" {
		return len(b), nil
	}
	return f.w.Write(b)
}

func TestParseEpAddress(t *testing.T) {
	a, err := parseEpAddress("acme.team1.ops1")
	if err != nil || a.String() != "acme.team1.ops1" {
		t.Errorf("%v %v", a, err)
	}
	for _, in := range []string{"ops1", "acme.ops1", "acme.team1.ops1.x", "Acme.team1.ops1", "acme_team1", "acme_team1_ops1", "acme/team1/ops1", ""} {
		if _, err := parseEpAddress(in); err == nil || !strings.Contains(err.Error(), "write owner.group.name") {
			t.Errorf("%q: err %v", in, err)
		}
	}
}
