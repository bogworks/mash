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
