package main

import (
	"bytes"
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
	if c != 2 || e != "" || !strings.Contains(o, `"error": "--endpoint \"bob\" is not an endpoint address: `+want) && !strings.Contains(o, `"hint":`) {
		t.Errorf("json: %d %q %q", c, o, e)
	}
	// a good address is not refused, and help changes nothing
	if _, e, _ = run(map[string]string{}, "status", "--endpoint", "alice.dev.design"); strings.Contains(e, "not an endpoint address") {
		t.Errorf("good: %q", e)
	}
	if o, _, c = run(map[string]string{}, "status", "--help", "--endpoint", "bob"); c != 0 || o == "" {
		t.Errorf("help: %d %q", c, o)
	}
}
