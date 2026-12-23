package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nats-io/nkeys"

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
	setupHint   = "hint: " + setupFix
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
		{[]string{"endpoint", "renew", a}, true},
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
				j.Error != "mash is not set up here"+note || j.Hint != setupFix {
				t.Errorf("--json: %d %q %q", code, out, errb)
			}
		})
	}
}

// An endpoint named by MASH_ENDPOINT on a machine with no server, no config folder and no HOME is not set up either:
// the missing folder is not what the person is told.
func TestNotSetUpNoHome(t *testing.T) {
	env := map[string]string{"MASH_ENDPOINT": "acme.demo.alice"}
	for _, c := range []struct {
		args []string
		note string
	}{
		{[]string{"status"}, ""},
		{[]string{"endpoint", "list"}, ""},
		{[]string{"endpoint", "create", "acme.demo.bob"}, "; nothing was changed"},
		{[]string{"endpoint", "renew", "acme.demo.bob"}, "; nothing was changed"},
	} {
		out, errb, code := runIn(env, c.args...)
		if want := notSetUpMsg + c.note + "\n" + setupHint + "\n"; out != "" || errb != want || code != 1 {
			t.Errorf("%v: %d %q %q, want stderr %q", c.args, code, out, errb, want)
		}
	}
	out, errb, code := runIn(env, "doctor")
	if !strings.HasPrefix(out, "config     FAIL  mash is not set up here\n") || errb != setupHint+"\n" || code != 1 {
		t.Errorf("doctor: %d %q %q", code, out, errb)
	}
}

// A server named by the environment alone, with no config.json and no owner: the fix is not `init` (the environment
// route works with an owner from MASH_ENDPOINT or --endpoint), so the message says what to give, and the hint is doctor.
func TestNotSetUpServerButNoConfig(t *testing.T) {
	env := emptyHome(t)
	env["MASH_SERVER"] = "tls://x:4222"
	want := "error: no owner is set: use --endpoint OWNER.GROUP.NAME, MASH_ENDPOINT, or\n       \"owner\" in config.json\nhint: mashctl doctor\n"
	_, errb, code := runIn(env, "endpoint", "list")
	if errb != want || code != 1 {
		t.Errorf("%d %q", code, errb)
	}
	within80(t, "no owner", errb)
	want = "error: no owner is set: use --endpoint OWNER.GROUP.NAME, MASH_ENDPOINT, or\n       \"owner\" in config.json; nothing was changed\nhint: mashctl doctor\n"
	_, errb, code = runIn(env, "endpoint", "suspend", "acme.demo.alice")
	if errb != want || code != 1 {
		t.Errorf("suspend: %d %q", code, errb)
	}
	within80(t, "no owner, writes", errb)
}

// A config.json that exists but names no server (here only an owner) is not "not set up here": the server is what is
// missing, and the words are the ones mashctl always used for it.
func TestConfigWithoutServer(t *testing.T) {
	env := emptyHome(t)
	if err := os.WriteFile(filepath.Join(env["MASH_CONFIG_DIR"], "config.json"), []byte(`{"owner":"acme"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	line := "error: no server is configured: set MASH_SERVER, or \"servers\" in config.json"
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"endpoint", "list"}, line + "\nhint: mashctl doctor\n"},
		{[]string{"endpoint", "create", "acme.demo.alice"}, line + ";\n       nothing was changed\nhint: mashctl doctor\n"},
	} {
		_, errb, code := runIn(env, c.args...)
		if errb != c.want || code != 1 {
			t.Errorf("%v: %d %q, want %q", c.args, code, errb, c.want)
		}
		within80(t, strings.Join(c.args, " "), errb)
	}
	// status says the same as every other verb: there is no configured server it could have a word of its own for
	out, errb, code := runIn(env, "status")
	if out != "" || errb != line+"\nhint: mashctl doctor\n" || code != 1 {
		t.Errorf("status: %d %q %q", code, out, errb)
	}
	within80(t, "status", errb)
	out, errb, code = runIn(env, "status", "--json")
	var j struct{ Error, Hint string }
	if err := json.Unmarshal([]byte(out), &j); err != nil || errb != "" || code != 1 ||
		j.Error != `no server is configured: set MASH_SERVER, or "servers" in config.json` || j.Hint != "mashctl doctor" {
		t.Errorf("status --json: %d %q %q", code, out, errb)
	}
}

// A config.json that exists but names no owner is set up half way: its own words, a hint that is a command, and no
// line past 80 columns.
func TestHalfSetUpHasNoOwner(t *testing.T) {
	env := emptyHome(t)
	if err := os.WriteFile(filepath.Join(env["MASH_CONFIG_DIR"], "config.json"), []byte(`{"servers":["tls://x:4222"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"endpoint", "list"}, {"endpoint", "create", "acme.demo.alice"}, {"endpoint", "suspend", "acme.demo.alice"}} {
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
		rep.Checks[0].Fix == nil || *rep.Checks[0].Fix != setupFix {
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
	// --json is unchanged: the address and the same fields, nothing about the default owner
	out, errb, code = h.run("endpoint", "create", "other.demo.fay", "--json")
	var j map[string]any
	if err := json.Unmarshal([]byte(out), &j); err != nil || code != 0 {
		t.Fatalf("json: %d %v %q %q", code, err, out, errb)
	}
	var fields []string
	for k := range j {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	if got := strings.Join(fields, " "); got != "address creds dry_run installed_here join_file" || j["address"] != "other.demo.fay" {
		t.Fatalf("json: fields %q, address %v: %q", got, j["address"], out)
	}
}

// The name stays on the first line unless it does not fit there; the note is the next line, split after its comma
// when two 32-character owners make it too long, and no line passes 80 columns.
func TestOtherOwnerLineFolds(t *testing.T) {
	target := func(owner, addr string) epTarget {
		tg := epTarget{}
		tg.cfg.Owner = owner
		var err error
		if tg.addr, err = sap.ParseAddress(addr); err != nil {
			t.Fatal(err)
		}
		return tg
	}
	o32, d32 := strings.Repeat("o", 32), strings.Repeat("d", 32)
	for _, c := range []struct{ name, got, want string }{
		{"long name", headNameOwner("Created endpoint", target("acme", "otherowner."+strings.Repeat("g", 26)+"."+strings.Repeat("a", 26))),
			"Created endpoint\n  otherowner." + strings.Repeat("g", 26) + "." + strings.Repeat("a", 26) + "\n  (owner otherowner, not your default acme)"},
		{"note on its own line", headNameOwner("Created endpoint", target("acme", "otherowner."+strings.Repeat("g", 20)+"."+strings.Repeat("a", 20))),
			"Created endpoint otherowner." + strings.Repeat("g", 20) + "." + strings.Repeat("a", 20) + "\n  (owner otherowner, not your default acme)"},
		{"two 32-character owners", headNameOwner("Created endpoint", target(d32, o32+".g.a")),
			"Created endpoint " + o32 + ".g.a\n  (owner " + o32 + ",\n  not your default " + d32 + ")"},
		{"short", headNameOwner("Created endpoint", target("acme", "other.demo.dave")),
			"Created endpoint other.demo.dave (owner other, not your default acme)"},
		{"under a policy", policyHeadline(target("acme", "other.demo.dave"), "created other.demo.dave on 2 of 2 servers"),
			"created other.demo.dave on 2 of 2 servers (owner other, not your default acme)"},
		{"under a policy, own owner", policyHeadline(target("acme", "acme.demo.dave"), "created acme.demo.dave on 2 of 2 servers"),
			"created acme.demo.dave on 2 of 2 servers"},
	} {
		if c.got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, c.got, c.want)
		}
		within80(t, c.name, c.got)
	}
}

// policyHeadline is the first lines epPrint writes for a create under a policy whose headline is head.
func policyHeadline(t epTarget, head string) string {
	var out bytes.Buffer
	epPrint(&out, "create", t, epResult{policy: &policyCreated{head: head}}, false, false)
	lines := strings.Split(out.String(), "\n")
	if strings.HasPrefix(lines[1], "  (owner ") {
		return lines[0] + "\n" + lines[1]
	}
	return lines[0]
}

// A dry run names the owner too, for a create and for a reissue.
func TestDryRunOtherOwnerLine(t *testing.T) {
	h := newFleetEnv(t)
	if out, errb, code := h.run("endpoint", "create", "other.demo.erin"); code != 0 { // a reissue needs the endpoint
		t.Fatalf("create: %d %q %q", code, out, errb)
	}
	for verb, head := range map[string]string{"create": "Would create endpoint", "reissue": "Would reissue credentials for"} {
		name := "other.demo.erin"
		if verb == "create" {
			name = "other.demo.gus"
		}
		out, errb, code := h.run("endpoint", verb, name, "--dry-run")
		want := head + " " + name + " (owner other, not your default " + h.e.Owner + ")\n"
		if code != 0 || !strings.HasPrefix(out, want) {
			t.Errorf("%s --dry-run: %d %q %q, want prefix %q", verb, code, out, errb, want)
		}
	}
}

// doctor's config row names the missing owner before the missing admin_creds, in the words every other verb uses for
// it: a config.json with no owner says so, and a server with no config.json says where an owner can be set; an owner
// and no admin_creds says "no admin_creds"; in text and under --json.
func TestDoctorConfigOwnerBeforeAdminCreds(t *testing.T) {
	kp, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	const (
		inFile = `config.json has no "owner"`
		noFile = `no owner is set: use --endpoint OWNER.GROUP.NAME, MASH_ENDPOINT, or "owner" in config.json`
	)
	folded := strings.Replace(noFile, " MASH_ENDPOINT", "\n"+strings.Repeat(" ", 17)+"MASH_ENDPOINT", 1)
	for _, c := range []struct{ name, json, why, text string }{
		{"server only", `{"servers":["tls://x:4222"]}`, inFile, inFile},
		{"owner, no admin_creds", `{"servers":["tls://x:4222"],"owner":"alice"}`, "no admin_creds in the configuration", "no admin_creds in the configuration"},
		{"server and a key, nothing else", `{"servers":["tls://x:4222"],"signing_key_pub":"` + pub + `"}`, inFile, inFile},
		{"server from the environment, no config.json", "", noFile, folded},
	} {
		env := emptyHome(t)
		if c.json == "" {
			env["MASH_SERVER"] = "tls://x:4222"
		} else if err := os.WriteFile(filepath.Join(env["MASH_CONFIG_DIR"], "config.json"), []byte(c.json), 0o600); err != nil {
			t.Fatal(err)
		}
		out, errb, code := runIn(env, "doctor")
		if code != 1 || !strings.HasPrefix(out, "config     FAIL  "+c.text+"\nserver ") || errb != setupHint+"\n" {
			t.Errorf("%s: doctor: %d %q %q, want config FAIL %q", c.name, code, out, errb, c.text)
		}
		within80(t, c.name, out)
		out, _, _ = runIn(env, "doctor", "--json")
		var rep struct {
			Checks []struct {
				Name, State string
				Detail, Fix *string
			}
		}
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("%s: doctor --json: %v: %q", c.name, err, out)
		}
		if len(rep.Checks) == 0 || rep.Checks[0].Name != "config" || rep.Checks[0].State != "fail" || rep.Checks[0].Detail == nil || *rep.Checks[0].Detail != c.why ||
			rep.Checks[0].Fix == nil || *rep.Checks[0].Fix != setupFix {
			t.Errorf("%s: doctor --json: %q", c.name, out)
		}
	}
}
