package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
