package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bogworks/mash/internal/sap"
)

// runIn runs mashctl with env and returns stdout, stderr and the exit code.
func runIn(env map[string]string, args ...string) (string, string, int) {
	var out, errb bytes.Buffer
	code := runEnv(args, func(k string) string { return env[k] }, &out, &errb)
	return out.String(), errb.String(), code
}

// emptyHome is an environment with a config folder that holds no config.json.
func emptyHome(t *testing.T) map[string]string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return map[string]string{"HOME": t.TempDir(), "MASH_CONFIG_DIR": dir}
}

func within80(t *testing.T, what, s string) {
	t.Helper()
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, "hint: ") {
			continue // a hint that carries a command may pass 80 columns
		}
		if utf8.RuneCountInString(l) > 80 {
			t.Errorf("%s: a line passes 80 columns: %q", what, l)
		}
	}
}

const (
	notSetUpMsg = "error: mash is not set up here"
	setupHint   = "hint: mashctl init --config mash-setup.yaml"
)

// Every verb that needs configuration says the same thing when there is none, in text and in --json, and a verb that
// changes something says nothing was changed.
func TestNotSetUpEveryVerb(t *testing.T) {
	const a = "acme.demo.alice"
	verbs := []struct {
		args   []string
		writes bool
	}{
		{[]string{"status"}, false},
		{[]string{"endpoint", "list"}, false},
		{[]string{"endpoint", "show", a}, false},
		{[]string{"endpoint", "inbox", a}, false},
		{[]string{"endpoint", "create", a}, true},
		{[]string{"endpoint", "create", a, "--out", "a.join"}, true},
		{[]string{"endpoint", "reissue", a}, true},
		{[]string{"endpoint", "delete", a, "--yes"}, true},
		{[]string{"endpoint", "set", a, "role=x"}, true},
		{[]string{"endpoint", "unset", a, "role"}, true},
		{[]string{"endpoint", "suspend", a}, true},
		{[]string{"endpoint", "resume", a}, true},
		{[]string{"limits", "apply"}, true},
	}
	for _, v := range verbs {
		name := strings.Join(v.args, " ")
		t.Run(name, func(t *testing.T) {
			env := emptyHome(t)
			note := ""
			if v.writes {
				note = "; nothing was changed"
			}
			want := notSetUpMsg + note + "\n" + setupHint + "\n"
			out, errb, code := runIn(env, v.args...)
			if out != "" || errb != want || code != 1 {
				t.Errorf("text: %d %q %q, want stderr %q", code, out, errb, want)
			}
			within80(t, name, errb)
			out, errb, code = runIn(env, append(append([]string{}, v.args...), "--json")...)
			var j struct{ Error, Hint string }
			if err := json.Unmarshal([]byte(out), &j); err != nil || errb != "" || code != 1 ||
				j.Error != "mash is not set up here"+note || j.Hint != "mashctl init --config mash-setup.yaml" {
				t.Errorf("--json: %d %q %q", code, out, errb)
			}
		})
	}
}

// A server named by the environment alone, with no config and so no owner, is not set up either.
func TestNotSetUpServerButNoConfig(t *testing.T) {
	env := emptyHome(t)
	env["MASH_SERVER"] = "tls://x:4222"
	_, errb, code := runIn(env, "endpoint", "list")
	if errb != notSetUpMsg+"\n"+setupHint+"\n" || code != 1 {
		t.Errorf("%d %q", code, errb)
	}
}

// A config.json that exists but names no owner is set up half way: its own words, a hint that is a command, and no
// line past 80 columns.
func TestHalfSetUpHasNoOwner(t *testing.T) {
	env := emptyHome(t)
	if err := os.WriteFile(filepath.Join(env["MASH_CONFIG_DIR"], "config.json"), []byte(`{"servers":["tls://x:4222"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"endpoint", "list"}, {"status"}, {"endpoint", "create", "acme.demo.alice"}, {"endpoint", "suspend", "acme.demo.alice"}} {
		note := ""
		if len(args) > 1 && (args[1] == "create" || args[1] == "suspend") {
			note = "; nothing was changed"
		}
		want := "error: config.json has no \"owner\"" + note + "\n" + setupHint + "\n"
		out, errb, code := runIn(env, args...)
		if out != "" || errb != want || code != 1 {
			t.Errorf("%v: %d %q %q, want %q", args, code, out, errb, want)
		}
		if strings.Contains(errb, "not set up") {
			t.Errorf("%v: a config that exists is not 'not set up': %q", args, errb)
		}
		within80(t, strings.Join(args, " "), errb)
	}
}

// doctor's config row says the same words and carries the fix in the hint and in --json; the later rows stay skip.
func TestDoctorNotSetUp(t *testing.T) {
	env := emptyHome(t)
	out, errb, code := runIn(env, "doctor")
	wantOut := "config     FAIL  mash is not set up here\nserver     skip  needs the config\nsign-in    skip  needs the server\n" +
		"storage    skip  needs sign-in\nendpoints  skip  needs the storage\nkeys       skip  needs sign-in\n\n1 problem.\n"
	if out != wantOut || errb != setupHint+"\n" || code != 1 {
		t.Errorf("doctor: %d %q %q", code, out, errb)
	}
	out, _, _ = runIn(env, "doctor", "--json")
	var rep struct {
		Checks []struct {
			Name, State string
			Detail, Fix *string
		}
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("doctor --json: %v: %q", err, out)
	}
	if len(rep.Checks) == 0 || rep.Checks[0].Name != "config" || rep.Checks[0].Detail == nil || *rep.Checks[0].Detail != "mash is not set up here" ||
		rep.Checks[0].Fix == nil || *rep.Checks[0].Fix != "mashctl init --config mash-setup.yaml" {
		t.Errorf("doctor --json: %q", out)
	}
	for _, c := range rep.Checks[1:] {
		if c.State != "skip" {
			t.Errorf("row %s is %s, want skip", c.Name, c.State)
		}
	}
}

// A create for an owner other than the configured one succeeds and the line says whose it is; the same owner prints as
// before, and so does a reissue.
func TestCreateOtherOwnerLine(t *testing.T) {
	h := newFleetEnv(t)
	other := "other.demo.dave"
	out, errb, code := h.run("endpoint", "create", other)
	want := "Created endpoint other.demo.dave (owner other, not your default " + h.e.Owner + ")\n"
	if code != 0 || !strings.HasPrefix(out, want) {
		t.Fatalf("other owner: %d %q %q", code, out, errb)
	}
	within80(t, "other owner", strings.SplitN(out, "\n", 2)[0]) // the first line; the next step names a temporary folder
	out, errb, code = h.run("endpoint", "reissue", other)
	want = "Reissued credentials for other.demo.dave (owner other, not your default " + h.e.Owner + ")\n"
	if code != 0 || !strings.HasPrefix(out, want) {
		t.Fatalf("reissue other owner: %d %q %q", code, out, errb)
	}
	same := ad("erin")
	out, errb, code = h.run("endpoint", "create", same.String())
	if code != 0 || !strings.HasPrefix(out, "Created endpoint "+same.String()+"\n") || strings.Contains(out, "not your default") {
		t.Fatalf("same owner: %d %q %q", code, out, errb)
	}
	out, _, code = h.run("endpoint", "reissue", same.String())
	if code != 0 || !strings.HasPrefix(out, "Reissued credentials for "+same.String()+"\n") {
		t.Fatalf("reissue same owner: %d %q", code, out)
	}
	// --json is unchanged: the address and nothing about the default owner
	out, _, code = h.run("endpoint", "create", "other.demo.fay", "--json")
	if code != 0 || strings.Contains(out, "default") {
		t.Fatalf("json: %d %q", code, out)
	}
}

// A long address moves the note to the second line with the name, and no line passes 80 columns.
func TestOtherOwnerLineFolds(t *testing.T) {
	long := epTarget{}
	long.cfg.Owner = "acme"
	var err error
	long.addr, err = sap.ParseAddress("otherowner." + strings.Repeat("g", 26) + "." + strings.Repeat("a", 26))
	if err != nil {
		t.Fatal(err)
	}
	got := headNameOwner("Created endpoint", long)
	if !strings.HasPrefix(got, "Created endpoint\n  otherowner.") || !strings.HasSuffix(got, "\n  (owner otherowner, not your default acme)") {
		t.Errorf("folded: %q", got)
	}
	within80(t, "folded", got)
}
