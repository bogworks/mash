package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// Every usage error of mash has the shape of mashctl's (ADR 0242): `error: <what>`, `hint: <the help of the verb>`,
// exit 2; with --json the object carries the same two things.

func wantMashUsage(t *testing.T, args []string, msg, hint string) {
	t.Helper()
	r := usageRun(t, args)
	want := "error: " + msg + "\nhint: " + hint + "\n"
	if r.code != 2 || r.out != "" || r.errs != want {
		t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit 2, stderr %q", args, r.code, r.out, r.errs, want)
	}
	if args[0] == "serve" { // serve has no --json form
		return
	}
	j := usageRun(t, append([]string{"--json"}, args...))
	var obj map[string]string
	if err := json.Unmarshal([]byte(j.out), &obj); err != nil {
		t.Errorf("%v --json: stdout %q is not a JSON object", args, j.out)
		return
	}
	if j.code != 2 || j.errs != "" || len(obj) != 2 || obj["error"] != msg || obj["hint"] != hint {
		t.Errorf("%v --json: exit %d, stdout %q, stderr %q", args, j.code, j.out, j.errs)
	}
}

func TestMashUsageErrorShapes(t *testing.T) {
	long := strings.Repeat("x", 60)
	for _, c := range []struct {
		args      []string
		msg, hint string
	}{
		{[]string{"--bogus"}, "unknown flag --bogus", "mash --help"},
		{[]string{"--bogus=secret"}, "unknown flag --bogus", "mash --help"},
		{[]string{"--bogus", "status"}, "unknown flag --bogus", "mash status --help"},
		{[]string{"status", "--bogus"}, "unknown flag --bogus", "mash status --help"},
		{[]string{"status", "--bogus=secret"}, "unknown flag --bogus", "mash status --help"},
		{[]string{"frob"}, `unknown command "frob"`, "mash --help"},
		{[]string{"help", "frob"}, `unknown command "frob"`, "mash --help"},
		{[]string{"frob", "--bogus"}, `unknown command "frob"`, "mash --help"},
		{[]string{"status", "extra"}, `unexpected argument "extra"`, "mash status --help"},
		{[]string{"key", "frob"}, `unknown command "frob"`, "mash key --help"},
		{[]string{"key", "--bogus"}, "unknown flag --bogus", "mash key --help"},
		{[]string{"key", "create", "--bogus"}, "unknown flag --bogus", "mash key create --help"},
		{[]string{"serve", "--bogus"}, "unknown flag --bogus", "mash serve --help"},
		{[]string{"serve", "extra"}, `unexpected argument "extra"`, "mash serve --help"},
		// a secret-shaped or long word is not echoed
		{[]string{"status", "eyJhbGciOiJIUzI1NiJ9"}, "unexpected argument", "mash status --help"},
		{[]string{"status", "SUAABCDEFGHIJKLMNOPQRSTUVWXYZ"}, "unexpected argument", "mash status --help"},
		{[]string{"status", "nats://user:pw@host"}, "unexpected argument", "mash status --help"},
		{[]string{"status", long}, "unexpected argument", "mash status --help"},
		{[]string{"eyJhbGciOiJIUzI1NiJ9"}, "unknown command", "mash --help"},
		{[]string{long}, "unknown command", "mash --help"},
		{[]string{"--" + long}, "unknown flag --" + strings.Repeat("x", 38) + "...", "mash --help"},
	} {
		wantMashUsage(t, c.args, c.msg, c.hint)
	}
}

type usageResult struct {
	out, errs string
	code      int
}

func usageRun(t *testing.T, args []string) usageResult {
	t.Helper()
	out, errs, code := statusOut(t, map[string]string{"HOME": t.TempDir()}, args...)
	return usageResult{out, errs, code}
}
