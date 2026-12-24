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
		// a flag where help expects a command is an unknown flag: its name only
		{[]string{"help", "--bogus"}, "unknown flag --bogus", "mash --help"},
		{[]string{"help", "--bogus=secret"}, "unknown flag --bogus", "mash --help"},
		{[]string{"help", "-x=secret"}, "unknown flag -x", "mash --help"},
		{[]string{"help", "--bogus=secret", "status"}, "unknown flag --bogus", "mash status --help"},
		// a global option left without its value keeps the hint of the command
		{[]string{"status", "--endpoint"}, "--endpoint needs a value", "mash status --help"},
		{[]string{"key", "create", "--creds"}, "--creds needs a value", "mash key create --help"},
		{[]string{"prompt", "--server"}, "--server needs a value", "mash prompt --help"},
		{[]string{"--config-dir", "status", "--endpoint"}, "--endpoint needs a value", "mash --help"},
		{[]string{"--bogus", "key", "create"}, "unknown flag --bogus", "mash key create --help"},
		{[]string{"--bogus", "prompt"}, "unknown flag --bogus", "mash prompt --help"},
		{[]string{"frob", "--bogus"}, `unknown command "frob"`, "mash --help"},
		{[]string{"status", "extra"}, `unexpected argument "extra"`, "mash status --help"},
		// --json=true as the value of another flag does not ask for JSON
		{[]string{"who", "--role", "--json=true", "--bogus"}, "unknown flag --bogus", "mash who --help"},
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
		{[]string{"--" + long}, "unknown flag", "mash --help"},
	} {
		wantMashUsage(t, c.args, c.msg, c.hint)
	}
}

// --json with a value is refused, and the refusal is in JSON wherever it stands, as mashctl's is (ADR 0242, ADR 0250).
func TestMashJSONWithValueIsRefusedInJSON(t *testing.T) {
	check := func(args []string, msg, hint string) {
		t.Helper()
		r := usageRun(t, args)
		if want := `{"error":"` + msg + `","hint":"` + hint + `"}` + "\n"; r.code != 2 || r.errs != "" || r.out != want {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit 2, stdout %q", args, r.code, r.out, r.errs, want)
		}
	}
	const unknown = "--json takes no value"
	check([]string{"--json=true"}, unknown, "mash --help")
	check([]string{"help", "--json=true"}, unknown, "mash --help")
	check([]string{"key", "--json=true"}, unknown, "mash key --help")
	check([]string{"key", "--json=true", "create"}, unknown, "mash key --help")
	check([]string{"serve", "--json=true"}, unknown, "mash serve --help")
	// hook does not run, and exits 0 so that it never blocks a session
	if r := usageRun(t, []string{"hook", "--json=true"}); r.code != 0 || r.out != "" || r.errs != "mash hook: "+unknown+"\n" {
		t.Errorf("hook: exit %d, stdout %q, stderr %q", r.code, r.out, r.errs)
	}
	for _, v := range []string{"send", "inbox", "read", "who", "status", "doctor", "version", "join", "key create"} {
		words, hint := strings.Fields(v), "mash "+v+" --help"
		check(append([]string{"--json=true"}, words...), unknown, hint)
		check(append(append([]string{}, words...), "--json=true"), unknown, hint)
	}
	// another usage error on the same line is in JSON too
	check([]string{"frob", "--json=true"}, `unknown command \"frob\"`, "mash --help")
	check([]string{"who", "--json=true", "--endpoint"}, "--endpoint needs a value", "mash who --help")
	// a refused setting, found before the arguments are read
	bad := map[string]string{"HOME": t.TempDir(), skipVar: "yes"}
	if out, errb, code := statusOut(t, bad, "--json=true", "who"); code != 1 || errb != "" || !strings.HasPrefix(out, `{"error":"`+skipVar) {
		t.Errorf("refused setting: exit %d, stdout %q, stderr %q", code, out, errb)
	}
	// in the words of a prompt it is text, so that refusal is too
	for _, args := range [][]string{{"prompt", "a.b.c", "--json=true"}, {"--server", "tls://x:4222", "prompt", "a.b.c", "--json=true"}} {
		if out, errb, code := statusOut(t, bad, args...); code != 1 || out != "" || !strings.HasPrefix(errb, "error: "+skipVar) {
			t.Errorf("%v, refused setting: exit %d, stdout %q, stderr %q", args, code, out, errb)
		}
	}
	// after "--" it is text, not an option
	for _, args := range [][]string{{"status", "--", "--json=true"}, {"status", "--", "--json"}} {
		if r := usageRun(t, args); r.code != 2 || r.out != "" || !strings.HasPrefix(r.errs, "error: unexpected argument") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, r.code, r.out, r.errs)
		}
	}
}

// The value of a flag is never printed, wherever the flag stands around help.
func TestMashHelpNeverPrintsAFlagValue(t *testing.T) {
	const secret = "FAKE-not-a-real-secret"
	for _, c := range []string{
		"help --bogus=S", "help -x=S", "help -- --bogus=S", "help --bogus=S key", "help frob --bogus=S",
		"help key --x=S", "help key create --x=S", "help send --x=S", "help serve --x=S", "help prompt --x=S",
		"--help --x=S", "-h --x=S", "--x=S help", "key help --x=S", "key --help --x=S", "key create --help --x=S",
		"send --help --x=S", "serve --help --x=S", "version --help --x=S",
	} {
		args := strings.Fields(strings.ReplaceAll(c, "=S", "="+secret))
		for _, a := range [][]string{args, append([]string{"--json"}, args...)} {
			if r := usageRun(t, a); strings.Contains(r.out+r.errs, secret) {
				t.Errorf("%v: value printed: exit %d, stdout %q, stderr %q", a, r.code, r.out, r.errs)
			}
		}
	}
}

// `mash help --help` and `mash help -h` are the tool's own help: the flag exists.
func TestMashHelpOfHelp(t *testing.T) {
	for _, f := range []string{"--help", "-h"} {
		if r := usageRun(t, []string{"help", f}); r.code != 0 || r.errs != "" || r.out != usageRun(t, []string{"help"}).out {
			t.Errorf("help %s: exit %d, stdout %q, stderr %q", f, r.code, r.out, r.errs)
		}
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
