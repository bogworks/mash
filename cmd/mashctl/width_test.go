package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/sap"
)

// Nothing a person reads passes 80 columns (standing order 18). These tests run the commands with an address of
// 64 characters (the longest there is) and a folder of 96 and read every line of stdout and stderr: each passes no more than 80 columns,
// except a path alone on its line and a command to paste. A table (endpoint list, inbox) is a plain table and is not
// read here; the JSON is the machine face and is not read either.

const (
	wideGroup = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wideInst  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func wideAddr() string { return "o." + wideGroup + "." + wideInst }

// wideRun runs args with the folds kept, and fails the test for a wide line in what it printed.
func wideRun(t *testing.T, h *fleetEnv, args ...string) (string, string, int) {
	t.Helper()
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
	so, se, code := h.run(args...)
	t.Logf("%v -> %d\n%s%s", args, code, so, se)
	if !strings.Contains(strings.Join(args, " "), "--json") {
		wideLines(t, so, se)
	}
	return so, se, code
}

func TestWidthEndpointVerbsLongAddressAndFolder(t *testing.T) {
	h := newFleetEnvAt(t, longDir(t, 96))
	a := wideAddr()
	for _, args := range [][]string{
		{"endpoint", "create", a, "--dry-run"},
		{"endpoint", "create", a},
		{"endpoint", "create", a}, // the address exists
		{"endpoint", "show", a},
		{"endpoint", "show", "o." + wideGroup + ".nobody"},
		{"endpoint", "inbox", a},
		{"endpoint", "inbox", a, "--detail"},
		{"endpoint", "suspend", a},
		{"endpoint", "resume", a},
		{"endpoint", "set", a, "role=builder", "description=" + strings.Repeat("word ", 30)},
		{"endpoint", "unset", a, "description"},
		{"endpoint", "set", a, "role=other", "--dry-run"},
		{"endpoint", "set", a, "role=builder"},
		{"endpoint", "reissue", a, "--dry-run"},
		{"endpoint", "reissue", a},
		{"endpoint", "reissue", a, "--detail"},
		{"endpoint", "delete", a, "--dry-run"},
		{"endpoint", "delete", a, "--yes", "--detail"},
		{"endpoint", "delete", a, "--yes"},
		{"endpoint", "show", a},
	} {
		wideRun(t, h, args...)
	}
}

func TestWidthCreateOutAndPublicKey(t *testing.T) {
	h := newFleetEnvAt(t, longDir(t, 96))
	aux := longDir(t, 96)
	_, pub, _ := epKey(t, aux, "one")
	a := wideAddr()
	out := filepath.Join(aux, "join.json")
	wideRun(t, h, "endpoint", "create", a, "--out", out, "--public-key", pub)
	wideRun(t, h, "endpoint", "create", a, "--out", out, "--public-key", pub) // the file and the address exist
	wideRun(t, h, "endpoint", "reissue", a, "--out", filepath.Join(aux, "again.json"), "--public-key", pub)
	if err := os.WriteFile(filepath.Join(aux, "bad.pub"), []byte("not-a-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wideRun(t, h, "endpoint", "create", "o.g.other", "--out", filepath.Join(aux, "o.json"), "--public-key", filepath.Join(aux, "bad.pub"))
	wideRun(t, h, "endpoint", "create", "o.g.other", "--out", filepath.Join(aux, "o.json"), "--public-key", filepath.Join(aux, "none.pub"))
}

func TestWidthStatusDoctorVersionLimitsRevoke(t *testing.T) {
	h := newFleetEnvAt(t, longDir(t, 96))
	for _, args := range [][]string{
		{"status"}, {"status", "--detail"}, {"doctor"}, {"doctor", "--detail"}, {"doctor", "--audit-users"},
		{"version"}, {"version", "--detail"},
		{"limits", "show"}, {"limits", "apply", "--dry-run"},
		{"endpoint", "list", "Not A Prefix"},
		{"add"}, {"reissue"}, {"retire"},
		{"--endpoint", "--json", "limits", "apply"},
		{"bogus"},
	} {
		wideRun(t, h, args...)
	}
	// without a server or credentials
	h.env["MASH_SERVER"] = "tls://" + strings.Repeat("h", 60) + ".example:4222"
	delete(h.env, "MASH_ADMIN_CREDS")
	for _, args := range [][]string{{"status"}, {"doctor"}, {"endpoint", "list"}, {"limits", "show"}} {
		wideRun(t, h, args...)
	}
}

func TestWidthWarnings(t *testing.T) {
	h := newFleetEnvAt(t, longDir(t, 96))
	h.env["MASH_LAUNCH_TOKEN"] = "sessionagent"
	if err := os.WriteFile(filepath.Join(h.dir, "config.json"), []byte(`{"servers":"tls://`+strings.Repeat("f", 40)+`.example:4222"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	wideRun(t, h, "limits", "show")
	h.env["MASH_STATE_DIR"] = t.TempDir()
	wideRun(t, h, "endpoint", "list")
	h.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = ""
	h.env["MASH_INSECURE_PLAINTEXT"] = "1"
	keepSkipWarning = true
	t.Cleanup(func() { keepSkipWarning = false })
	wideRun(t, h, "status")
}

func TestWidthInitSetupFile(t *testing.T) {
	e := newApplyEnv(t)
	a := newIniter(t, e)
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
	long := filepath.Join(longDir(t, 96), "setup.yaml")
	for _, run := range []func() (string, string, int){
		func() (string, string, int) { return a.run("init", "--config", long) },
		func() (string, string, int) {
			return a.run("init", "--config", filepath.Join(longDir(t, 96), "nope.yaml"))
		},
		func() (string, string, int) {
			junk := filepath.Join(longDir(t, 96), "junk.yaml")
			os.WriteFile(junk, []byte("servers: [\n"), 0o600)
			return a.run("init", "--config", junk)
		},
		func() (string, string, int) {
			a.vals["owner"] = nil
			defer func() { a.vals["owner"] = "alice" }()
			return a.run("init", "--config", a.setupPath())
		},
		func() (string, string, int) {
			a.vals["frobnicate"] = "x"
			defer delete(a.vals, "frobnicate")
			return a.run("init", "--config", a.setupPath())
		},
		func() (string, string, int) { return a.run("init") },
	} {
		so, se, _ := run()
		wideLines(t, so, se)
	}
}

// The session warning keeps the advice it always gave, with its `env -u` command whole, and folds as one text.
func TestSessionWarningFoldsAsOneText(t *testing.T) {
	cfg, env := loadCfg(t, "", map[string]string{"MASH_SERVER": "tls://env.example:4222", "MASH_ENDPOINT": "o.dev.x", "MASH_LAUNCH_TOKEN": "x"})
	var b bytes.Buffer
	announceTarget(cfg, env, &b, false)
	want := "warning: MASH_LAUNCH_TOKEN is set, so this shell looks like it is inside a mash\n" +
		"  session, and tls://env.example:4222 (MASH_SERVER) is that session's own\n" +
		"  server. To act on another server, run outside the session or with\n" +
		"  `env -u MASH_SERVER ...` (and the other MASH_* variables) and config.json.\n"
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

// The qualifier of a dry run stands in the headline; the address stands alone on the line below it.
func TestHeadNameBodyQualifierInHeadline(t *testing.T) {
	name := wideAddr()
	for _, c := range []struct{ head, body, want string }{
		{"Would delete endpoint", "and its empty inbox", "Would delete endpoint and its empty inbox\n  " + name},
		{"Would update endpoint", "role=builder", "Would update endpoint (role=builder)\n  " + name},
		{"Would update endpoint", "role", "Would update endpoint (role)\n  " + name},
	} {
		if got := headNameBody(c.head, name, c.body); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
	if got := headNameBody("Would delete endpoint", "o.g.b", "and its empty inbox"); got != "Would delete endpoint o.g.b and its empty inbox" {
		t.Errorf("a short address keeps one line: %q", got)
	}
}

// spaced is a path with a space in it that is wide enough to pass 80 columns in a message.
const spaced = "/tmp/alice files/bob and alice share this long folder name/far.join"

func TestPathHeadlineSpacedPath(t *testing.T) {
	for _, c := range []struct{ name, msg, want string }{
		{"exists", spaced + " already exists",
			"the file already exists\n  " + spaced},
		{"appeared", spaced + " appeared while the command ran; endpoint acme.demo.bob is recorded but " + spaced + " was not written",
			"a file appeared while the command ran\n  " + spaced + "\n  endpoint acme.demo.bob is recorded but the file was not written"},
		{"reissued", spaced + " appeared while the command ran; endpoint acme.demo.alice was reissued but " + spaced + " was not written",
			"a file appeared while the command ran\n  " + spaced + "\n  endpoint acme.demo.alice was reissued but the file was not written"},
	} {
		e := pathHeadline(cliframe.Failf("%s", c.msg), spaced)
		if e.Msg != c.msg {
			t.Errorf("%s: json message changed: %q", c.name, e.Msg)
		}
		if e.Text != c.want {
			t.Errorf("%s: text %q, want %q", c.name, e.Text, c.want)
		}
	}
	// the not-a-key message as the command makes it: the remedy goes to the hint, the rest is the message
	msg := spaced + " does not hold a NATS user public key (U, then 55 base32 characters)"
	e := pathHeadline(cliframe.Failf("%s", msg), spaced)
	want := "the public key file does not hold a NATS user public key\n  " + spaced + "\n  (a public key is U, then 55 base32 characters)"
	if e.Text != want || e.Msg != msg {
		t.Errorf("not a key: text %q msg %q", e.Text, e.Msg)
	}
	// two different paths are not the appeared refusal
	odd := spaced + " appeared while the command ran; endpoint acme.demo.bob is recorded but " + spaced + "x was not written"
	if e := pathHeadline(cliframe.Failf("%s", odd), spaced); e.Text != "" {
		t.Errorf("unequal paths got a headline: %q", e.Text)
	}
}

// A relative path, and one that holds the words of the refusal itself, are the path the command was given: whole.
func TestPathHeadlineGivenPath(t *testing.T) {
	for _, p := range []string{
		"alice files/bob and alice share this long folder name/and one more/far.join",
		"/tmp/alice files/x does not hold a NATS user public key (old)/a long enough name.pub",
	} {
		msg := p + " does not hold a NATS user public key (U, then 55 base32 characters)"
		e := pathHeadline(cliframe.Failf("%s", msg), "", p)
		want := "the public key file does not hold a NATS user public key\n  " + p + "\n  (a public key is U, then 55 base32 characters)"
		if e.Text != want || e.Msg != msg {
			t.Errorf("text %q msg %q", e.Text, e.Msg)
		}
		var out, errb bytes.Buffer
		cliframe.ReportFold(&out, &errb, e, false)
		if got := errb.String(); got != "error: "+want+"\n" {
			t.Errorf("folded: %q", got)
		}
	}
}

// --out and --public-key may be relative: the path is still whole, on a line of its own.
func TestEndpointRefusalsRelativeSpacedPath(t *testing.T) {
	h := newFleetEnv(t)
	t.Chdir(t.TempDir())
	dir := filepath.Join("alice files", "bob and alice share this long folder name for the test")
	file := filepath.Join(dir, "far.join")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, "far.seed") // never replaced: it holds a seed
	if err := os.WriteFile(kept, []byte(aSeed), 0o600); err != nil {
		t.Fatal(err)
	}
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
	for _, verb := range []string{"create", "reissue"} {
		_, se, code := h.run("endpoint", verb, ad("far").String(), "--out", kept)
		if code != 1 || se != "error: the file already exists\n  "+kept+"\n" {
			t.Errorf("%s --out: %d %q", verb, code, se)
		}
		_, se, code = h.run("endpoint", verb, ad("far").String(), "--public-key", file, "--out", "new.join")
		want := "error: the public key file does not hold a NATS user public key\n  " + file + "\n"
		if code != 1 || !strings.HasPrefix(se, want) {
			t.Errorf("%s --public-key: %d %q", verb, code, se)
		}
	}
}

func TestEndpointCreateExistsSpacedPath(t *testing.T) {
	h := newFleetEnv(t)
	dir := filepath.Join(t.TempDir(), "alice files", "bob and alice share this long folder name for the test")
	file := filepath.Join(dir, "far.join")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(aSeed), 0o600); err != nil {
		t.Fatal(err)
	}
	// the folds kept: what is asserted is where the lines break, which the unfolded text would hide
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
	_, se, code := h.run("endpoint", "create", ad("far").String(), "--out", file)
	if code != 1 || se != "error: the file already exists\n  "+file+"\n" {
		t.Errorf("text: %d %q", code, se)
	}
	for _, l := range strings.Split(se, "\n") {
		// only the path, alone on its line, may pass 80 columns
		if cellwidth.String(l) > cliframe.FoldWidth && l != "  "+file {
			t.Errorf("line of %d cells: %q", cellwidth.String(l), l)
		}
	}
	so, se, code := h.run("endpoint", "create", ad("far2").String(), "--out", file, "--json")
	var got map[string]string
	if err := json.Unmarshal([]byte(so), &got); err != nil {
		t.Fatalf("json: %v: %q", err, so)
	}
	if code != 1 || se != "" || len(got) != 1 || got["error"] != file+" already exists" {
		t.Errorf("json: %d %q %q", code, so, se)
	}
}

// The backup note of a wide path puts each path on a line of its own (standing order 18).
func TestBackupNoteSpacedPath(t *testing.T) {
	var short, long bytes.Buffer
	noteBackup(&short, "a.join", "a.join.bak.20261224T000000Z")
	if got, want := short.String(), "backed up a.join to a.join.bak.20261224T000000Z\n"; got != want {
		t.Errorf("short: %q", got)
	}
	bak := spaced + ".bak.20261224T000000Z"
	noteBackup(&long, spaced, bak)
	if got, want := long.String(), "backed up\n  "+spaced+"\n  to\n  "+bak+"\n"; got != want {
		t.Errorf("long: %q", got)
	}
}

// An error that already has a text of its own keeps it: a taken endpoint whose --out file has the endpoint's own name
// is refused for the endpoint, not for a file that is not there.
func TestTakenEndpointWithOutOfTheSameName(t *testing.T) {
	h := newFleetEnv(t)
	t.Chdir(t.TempDir())
	a := wideAddr()
	if _, se, code := h.run("endpoint", "create", a); code != 0 {
		t.Fatalf("create: %d %q", code, se)
	}
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
	_, se, code := h.run("endpoint", "create", a, "--out", a)
	if want := "error: the endpoint already exists\n  " + a + "\n"; code != 1 || se != want {
		t.Errorf("%d %q, want %q", code, se, want)
	}
	if !gone(t, a+".pending") {
		t.Error("the refused run left its .pending file")
	}
}

// A setup file named by a relative path with spaces stands whole on its own line, whether it is missing or wrong.
func TestSetupFileRelativeSpacedPath(t *testing.T) {
	a := newIniter(t, newApplyEnv(t))
	t.Chdir(t.TempDir())
	dir := filepath.Join("alice files", "bob and alice share this long folder name for the test")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	junk, missing := filepath.Join(dir, "a setup file.yaml"), filepath.Join(dir, "no such file.yaml")
	if err := os.WriteFile(junk, []byte("servers: [\"tls://x:4222\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
	for _, c := range []struct{ file, want string }{
		{junk, "error: setup file: missing key owner\n  " + junk + "\n"},
		{missing, "error: cannot read the setup file\n  " + missing + "\n"},
	} {
		_, se, code := a.run("init", "--config", c.file)
		if code != 1 || !strings.HasPrefix(se, c.want) {
			t.Errorf("%s: %d %q, want %q", c.file, code, se, c.want)
		}
	}
}

// wideOnly fails the test unless s is at most 80 characters and more than 80 terminal cells: a text that only the
// count of cells folds.
func wideOnly(t *testing.T, s string) {
	t.Helper()
	if r, c := utf8.RuneCountInString(s), cellwidth.String(s); r > cliframe.FoldWidth || c <= cliframe.FoldWidth {
		t.Fatalf("%d characters, %d cells: %q", r, c, s)
	}
}

// The lines a command lays out itself are measured in terminal cells: a character of two cells counts as two.
func TestOwnFoldsCountCells(t *testing.T) {
	const marker = "日本語"
	wideOnly(t, "Kept "+marker+" (no key), so mash can say this endpoint was deleted; you can remove it.")
	if got, want := keptMarkerLine(marker), "Kept this file (no key), so mash can say this endpoint was deleted:\n  "+marker+"\n"; got != want {
		t.Errorf("keptMarkerLine: %q, want %q", got, want)
	}

	one, two := strings.Repeat("東", 20), strings.Repeat("🙂", 20)
	wideOnly(t, "proved: "+one+", "+two)
	wideOnly(t, "  "+one+", "+two)
	if got, want := proofLine("proved", []string{one, two}), "proved:\n  "+one+",\n  "+two+"\n"; got != want {
		t.Errorf("proofLine: %q, want %q", got, want)
	}

	addr := strings.Repeat("東", 35)
	wideOnly(t, "No messages for "+addr+".")
	if got, want := inboxEmpty(addr), "No messages for\n  "+addr+"."; got != want {
		t.Errorf("inboxEmpty: %q, want %q", got, want)
	}
	wideOnly(t, "2 messages for "+addr+", 1 not delivered.")
	if got, want := inboxSummary(2, 1, addr, 0, false), "2 messages for\n  "+addr+",\n  1 not delivered."; got != want {
		t.Errorf("inboxSummary: %q, want %q", got, want)
	}

	// config.json "owner" is printed as it was written
	for _, c := range []struct{ def, want string }{
		{strings.Repeat("東", 20), "Created endpoint o.g.a\n  (owner o, not your default " + strings.Repeat("東", 20) + ")"},
		{strings.Repeat("東", 26), "Created endpoint o.g.a\n  (owner o,\n  not your default " + strings.Repeat("東", 26) + ")"},
	} {
		tg := epTarget{addr: sap.Address{Owner: "o", Group: "g", Instance: "a"}}
		tg.cfg.Owner = c.def
		wideOnly(t, "Created endpoint o.g.a (owner o, not your default "+c.def+")")
		if got := headNameOwner("Created endpoint", tg); got != c.want {
			t.Errorf("headNameOwner: %q, want %q", got, c.want)
		}
	}
}
