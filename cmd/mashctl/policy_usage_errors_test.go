//go:build policy

package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// The usage errors of `mashctl policy` have the shape of every other group (ADR 0242): `error: <what>`, then
// `hint: mashctl policy <verb> --help` for the verb the person was in (the group's help for the group), exit 2, no
// line past 80 columns; with --json the same two fields.

// wantPolicyUsageError checks args in text and, with --json written first, in JSON.
func wantPolicyUsageError(t *testing.T, args []string, msg, hint string) {
	t.Helper()
	p := newPolicyEnv(t)
	out, errb, code := p.run(args...)
	want := "error: " + msg + "\nhint: " + hint + "\n"
	if code != 2 || out != "" || errb != want {
		t.Errorf("%v: exit %d\n stdout %q\n stderr %q\nwant stderr %q", args, code, out, errb, want)
	}
	for _, l := range strings.Split(errb, "\n") {
		if len([]rune(l)) > 80 {
			t.Errorf("%v: %d columns: %q", args, len([]rune(l)), l)
		}
	}
	jout, jerr, jcode := p.run(append([]string{"--json"}, args...)...)
	var obj map[string]string
	if err := json.Unmarshal([]byte(jout), &obj); err != nil {
		t.Errorf("%v --json: stdout %q is not a JSON object", args, jout)
		return
	}
	if jcode != 2 || jerr != "" || len(obj) != 2 || obj["error"] != strings.ReplaceAll(msg, "\n  ", " ") || obj["hint"] != hint {
		t.Errorf("%v --json: exit %d, stdout %q, stderr %q", args, jcode, jout, jerr)
	}
}

func TestPolicyUsageErrorGroup(t *testing.T) {
	g := "mashctl policy --help"
	wantPolicyUsageError(t, []string{"policy"}, "policy needs a verb", g)
	wantPolicyUsageError(t, []string{"policy", "frob"}, `unknown command "frob"`, g)
	wantPolicyUsageError(t, []string{"policy", "--bogus"}, "unknown flag --bogus", g)
	wantPolicyUsageError(t, []string{"policy", strings.Repeat("x", 90)}, "unknown command", g)
	wantPolicyUsageError(t, []string{"policy", "SUAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, "unknown command", g)
	wantPolicyUsageError(t, []string{"policy", "nats://u:pw@host"}, "unknown command", g)
}

func TestPolicyUsageErrorUnknownFlagEveryVerb(t *testing.T) {
	for _, v := range []string{"check", "plan", "apply", "show", "explain"} {
		pos := []string{"policy", v}
		switch v {
		case "check", "plan", "apply":
			pos = append(pos, "p.json")
		case "explain":
			pos = append(pos, "acme.ops.alice", "acme.dev.carol")
		}
		h := "mashctl policy " + v + " --help"
		wantPolicyUsageError(t, append(append([]string{}, pos...), "--bogus"), "unknown flag --bogus", h)
		wantPolicyUsageError(t, append(append([]string{}, pos...), "--bogus=secret"), "unknown flag --bogus", h)
	}
}

func TestPolicyUsageErrorStrayArgumentAndMissingValue(t *testing.T) {
	wantPolicyUsageError(t, []string{"policy", "show", "extra"}, `unknown argument "extra"`, "mashctl policy show --help")
	wantPolicyUsageError(t, []string{"policy", "show", "nats://u:pw@host"}, "unknown argument", "mashctl policy show --help")
	wantPolicyUsageError(t, []string{"policy", "check", "a.json", "b.json"}, "check takes one file", "mashctl policy check --help")
	wantPolicyUsageError(t, []string{"policy", "plan", "a.json", "b.json"}, "plan takes one file", "mashctl policy plan --help")
	wantPolicyUsageError(t, []string{"policy", "apply", "a.json", "b.json"}, "apply takes one file", "mashctl policy apply --help")
	wantPolicyUsageError(t, []string{"policy", "apply", "p.json", "--expect-generation"}, "--expect-generation needs a generation number", "mashctl policy apply --help")
	wantPolicyUsageError(t, []string{"policy", "apply", "p.json", "--expect-generation", "x"}, `--expect-generation takes a generation number, not "x"`, "mashctl policy apply --help")
	wantPolicyUsageError(t, []string{"policy", "explain", "acme.ops.alice", "acme.dev.carol", "--verb"}, "--verb needs a value", "mashctl policy explain --help")
	wantPolicyUsageError(t, []string{"policy", "explain", "acme.ops.alice", "acme.dev.carol", "--verb", "frob"}, `"frob" is not a verb: use mail, prompt, status or heartbeat`, "mashctl policy explain --help")
	wantPolicyUsageError(t, []string{"policy", "explain", "acme.ops.alice"}, "explain needs two endpoint addresses: mashctl policy explain FROM TO", "mashctl policy explain --help")
}
