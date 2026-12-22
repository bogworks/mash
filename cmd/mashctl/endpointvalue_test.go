package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// A bad endpoint names where it was given: the flag when typed, MASH_ENDPOINT from the environment, with the help of
// the verb as its hint, exit 2, and no secret-shaped or long value echoed.
func TestBadEndpointNamesWhereItWasGiven(t *testing.T) {
	run := func(env map[string]string, args ...string) (string, string, int) {
		d := t.TempDir()
		env["HOME"], env["MASH_CONFIG_DIR"] = d, d
		var out, errb bytes.Buffer
		code := runEnv(args, func(k string) string { return env[k] }, &out, &errb)
		return out.String(), errb.String(), code
	}
	const want = "an endpoint address is owner.group.name, for example alice.dev.design"
	_, e, c := run(map[string]string{}, "status", "--endpoint", "bob")
	if c != 2 || !strings.HasPrefix(e, "error: --endpoint \"bob\" is not an endpoint address: ") || !strings.Contains(e, "alice.dev.design") || !strings.HasSuffix(e, "\nhint: mashctl status --help\n") {
		t.Errorf("flag: %d %q", c, e)
	}
	_, e, c = run(map[string]string{"MASH_ENDPOINT": "bob"}, "status")
	if c != 2 || !strings.HasPrefix(e, "error: MASH_ENDPOINT \"bob\" is not an endpoint address: ") || !strings.HasSuffix(e, "\nhint: mashctl status --help\n") {
		t.Errorf("env: %d %q", c, e)
	}
	// the flag beats the environment, and is the one named
	_, e, _ = run(map[string]string{"MASH_ENDPOINT": "x"}, "status", "--endpoint", "bob")
	if !strings.HasPrefix(e, "error: --endpoint ") {
		t.Errorf("both: %q", e)
	}
	// a secret-shaped value is not echoed
	_, e, _ = run(map[string]string{}, "status", "--endpoint", "eyJhbGciOiJIUzI1NiJ9")
	if strings.Contains(e, "eyJ") || !strings.HasPrefix(e, "error: --endpoint is not an endpoint address") {
		t.Errorf("secret: %q", e)
	}
	// --json: the same two things
	o, e, c := run(map[string]string{}, "status", "--json", "--endpoint", "bob")
	var obj map[string]string
	if err := json.Unmarshal([]byte(o), &obj); err != nil || c != 2 || e != "" || len(obj) != 2 ||
		obj["error"] != `--endpoint "bob" is not an endpoint address: `+want || obj["hint"] != "mashctl status --help" {
		t.Errorf("json: %d %q %q %v", c, o, e, err)
	}
	// a good address is not refused, and help changes nothing
	if _, e, _ = run(map[string]string{}, "status", "--endpoint", "alice.dev.design"); strings.Contains(e, "not an endpoint address") {
		t.Errorf("good: %q", e)
	}
	if o, _, c = run(map[string]string{}, "status", "--help", "--endpoint", "bob"); c != 0 || o == "" {
		t.Errorf("help: %d %q", c, o)
	}
}

// A value with a user and password is never printed, with a scheme or without one: not as an endpoint, not as a stray
// argument, not as an unknown word, in text or with --json.
func TestMashctlNeverPrintsAPassword(t *testing.T) {
	const password = "FAKE-not-a-real-password"
	for _, v := range []string{"user:" + password + "@host:4222", "user:" + password + "@nats.example.com:4222"} {
		for _, c := range []struct {
			env  string
			args []string
		}{
			{"", []string{"status", "--endpoint", v}},
			{"", []string{"status", "--endpoint=" + v}},
			{v, []string{"status"}},
			{"", []string{"limits", "show", "--endpoint", v}},
			{v, []string{"limits", "show"}},
			{"", []string{"doctor", "--endpoint", v}},
			{v, []string{"doctor"}},
			{v, []string{"endpoint", "list"}},
			{v, []string{"status", "--detail"}},
			{"", []string{v}},
			{"", []string{"status", v}},
			{"", []string{"limits", v}},
			{"", []string{"limits", "show", v}},
			{"", []string{"version", v}},
			{"", []string{"doctor", v}},
			{"", []string{"endpoint", v}},
			{"", []string{"endpoint", "list", v}},
		} {
			for _, js := range []bool{false, true} {
				args := slices.Clone(c.args)
				if js {
					args = append(args, "--json")
				}
				d := t.TempDir()
				env := map[string]string{"HOME": d, "MASH_CONFIG_DIR": d, "MASH_ENDPOINT": c.env}
				var out, errb bytes.Buffer
				runEnv(args, func(k string) string { return env[k] }, &out, &errb)
				if strings.Contains(out.String()+errb.String(), password) {
					t.Errorf("MASH_ENDPOINT=%q %v: password printed: stdout %q, stderr %q", c.env, args, &out, &errb)
				}
			}
		}
	}
}

// The value of a flag is never printed, wherever the flag stands around help.
func TestMashctlHelpNeverPrintsAFlagValue(t *testing.T) {
	const secret = "FAKE-not-a-real-secret"
	for _, c := range []string{
		"help --bogus=S", "help -x=S", "help key --x=S", "help limits --x=S", "help limits show --x=S",
		"--help --x=S", "-h --x=S", "--x=S help", "limits help --x=S", "limits --help --x=S", "limits --x=S help",
		"endpoint help --x=S", "endpoint --x=S help", "endpoint list --help --x=S", "status help --x=S",
		"doctor help --x=S", "init help --x=S", "version help --x=S",
	} {
		args := strings.Fields(strings.ReplaceAll(c, "=S", "="+secret))
		for _, a := range [][]string{args, append(slices.Clone(args), "--json")} {
			d := t.TempDir()
			env := map[string]string{"HOME": d, "MASH_CONFIG_DIR": d}
			var out, errb bytes.Buffer
			code := runEnv(a, func(k string) string { return env[k] }, &out, &errb)
			if strings.Contains(out.String()+errb.String(), secret) {
				t.Errorf("%v: value printed: exit %d, stdout %q, stderr %q", a, code, &out, &errb)
			}
		}
	}
}

// Group help is help whatever the endpoint is set to (ADR 0242).
func TestLimitsHelpWithABadEndpoint(t *testing.T) {
	for _, args := range [][]string{{"limits", "help"}, {"limits", "--json", "help"}} {
		d := t.TempDir()
		env := map[string]string{"HOME": d, "MASH_CONFIG_DIR": d, "MASH_ENDPOINT": "bob"}
		var out, errb bytes.Buffer
		if code := runEnv(args, func(k string) string { return env[k] }, &out, &errb); code != 0 || out.Len() == 0 || errb.Len() != 0 {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, &out, &errb)
		}
	}
}

// The hint names the verb typed, with global options written between the group and its verb (codex Low on #2532).
func TestBadEndpointHintNamesTheVerbPastGlobalOptions(t *testing.T) {
	for in, want := range map[string]string{
		"limits --json show --endpoint bob":           "mashctl limits show --help",
		"limits --json --json apply --endpoint bob":   "mashctl limits apply --help",
		"limits --endpoint bob --json show":           "mashctl limits show --help",
		"--json limits --json show --endpoint=bob":    "mashctl limits show --help",
		"limits --json --endpoint bob --detail apply": "mashctl limits apply --help",
	} {
		d := t.TempDir()
		env := map[string]string{"HOME": d, "MASH_CONFIG_DIR": d}
		var out, errb bytes.Buffer
		code := runEnv(strings.Fields(in), func(k string) string { return env[k] }, &out, &errb)
		if got := out.String() + errb.String(); code != 2 || !strings.Contains(got, "is not an endpoint address") || !strings.Contains(got, want) {
			t.Errorf("%s: exit %d, %q, want hint %q", in, code, got, want)
		}
	}
	// the same for a global option left without its value, where the arguments are as typed
	for in, want := range map[string]string{
		"limits --server status show --creds": "mashctl limits show --help",
		"endpoint --json show --creds":        "mashctl endpoint show --help",
		"limits --detail --server=x --ca":     "mashctl limits --help",
		"endpoint --no-color --config-dir":    "mashctl endpoint --help",
	} {
		if got := verbHint(strings.Fields(in)); got != want {
			t.Errorf("verbHint(%s) = %q, want %q", in, got, want)
		}
	}
}
