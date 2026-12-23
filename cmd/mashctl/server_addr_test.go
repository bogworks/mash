package main

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// addrCase is one server setting and the two lines every verb says about it.
type addrCase struct {
	name, server, errLine, hint string
}

var addrCases = []addrCase{
	{"no scheme", "notaurl", "error: notaurl is not a server address", "hint: use tls://host:4222"},
	{"host and port only", "127.0.0.1:4222", "error: 127.0.0.1:4222 is not a server address", "hint: use tls://host:4222"},
	{"empty host", "tls://", "error: tls:// is not a server address", "hint: use tls://host:4222"},
	{"port is not a number", "tls://h.example.com:four", "error: tls://h.example.com:four is not a server address", "hint: use tls://host:4222"},
	{"plain nats", "nats://127.0.0.1:4222", "error: nats://127.0.0.1:4222 is not encrypted", "hint: use tls://127.0.0.1:4222"},
	{"plain ws", "ws://ws.example.com:8080", "error: ws://ws.example.com:8080 is not encrypted", "hint: use wss://ws.example.com:8080"},
	{"plain ws, no port", "ws://ws.example.com", "error: ws://ws.example.com is not encrypted", "hint: use wss://ws.example.com:4222"},
	{"plain nats, no port", "nats://nats.example.com", "error: nats://nats.example.com is not encrypted", "hint: use tls://nats.example.com:4222"},
	{"plain nats, password", "nats://alice:s3cret@127.0.0.1:4222", "error: nats://***@127.0.0.1:4222 is not encrypted", "hint: use tls://127.0.0.1:4222"},
	{"a key as the host", "SUAFAKESEEDAAAAAAAAAAAAAAAA", "error: (value not shown) is not a server address", "hint: use tls://host:4222"},
	{"plain nats, a key as the host", "nats://SUAFAKESEEDAAAAAAAAAAAAAAAA:4222", "error: (value not shown) is not encrypted", "hint: use tls://host:4222"},
	{"plain ws, a key as the host", "ws://SUAFAKESEEDAAAAAAAAAAAAAAAA", "error: (value not shown) is not encrypted", "hint: use wss://host:4222"},
	{"list names the bad one", "tls://a.example.com:4222,notaurl", "error: notaurl is not a server address", "hint: use tls://host:4222"},
	{"list names the plain one", "tls://a.example.com:4222,nats://b.example.com:4222", "error: nats://b.example.com:4222 is not encrypted", "hint: use tls://b.example.com:4222"},
}

// addrEnv is an environment with the override unset, so a server setting alone is under test.
func addrEnv(t *testing.T, server string) *applyEnv {
	e := newApplyEnv(t).withDirectory()
	e.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = ""
	e.env["MASH_SERVER"] = server
	return e
}

func noOverrideWords(t *testing.T, label, all string) {
	t.Helper()
	for _, bad := range []string{"MASH_DANGEROUSLY", "refusing a plain", "every mash connection"} {
		if strings.Contains(all, bad) {
			t.Errorf("%s: carries %q:\n%s", label, bad, all)
		}
	}
	if strings.Contains(all, "s3cret") || strings.Contains(all, "FAKESEED") {
		t.Errorf("%s: carries the password:\n%s", label, all)
	}
}

// changesSomething is whether a verb of the list changes something on the server, so that its error adds a note.
func changesSomething(args []string) bool {
	for _, a := range args {
		if a == "--dry-run" {
			return false
		}
	}
	if len(args) < 2 {
		return false
	}
	switch args[0] + " " + args[1] {
	case "endpoint create", "endpoint reissue", "endpoint renew", "endpoint delete", "endpoint set", "endpoint unset", "endpoint suspend", "endpoint resume", "limits apply":
		return true
	}
	return false
}

// Every verb that uses the server says the same two lines for a server setting that is not an address, or is not
// encrypted, in text and in --json, and never the words of the override.
func TestServerAddressSaysWhatIsWrong(t *testing.T) {
	for _, tc := range addrCases {
		t.Run(tc.name, func(t *testing.T) {
			e := addrEnv(t, tc.server)
			for _, args := range [][]string{{"status"}, {"endpoint", "list"}, {"endpoint", "show", "alice.dev.x"}, {"endpoint", "create", "alice.dev.bob"}, {"endpoint", "reissue", "alice.dev.x"}, {"endpoint", "renew", "alice.dev.x"}, {"endpoint", "create", "alice.dev.bob", "--dry-run"}, {"endpoint", "reissue", "alice.dev.x", "--dry-run"}, {"endpoint", "renew", "alice.dev.x", "--dry-run"}, {"limits", "apply"}, {"limits", "apply", "--dry-run"}, {"endpoint", "delete", "alice.dev.x", "--yes"}, {"endpoint", "delete", "alice.dev.x", "--dry-run"}, {"endpoint", "set", "alice.dev.x", "role=writer"}, {"endpoint", "set", "alice.dev.x", "role=writer", "--dry-run"}, {"endpoint", "unset", "alice.dev.x", "role"}, {"endpoint", "suspend", "alice.dev.x"}, {"endpoint", "resume", "alice.dev.x"}} {
				out, errb, code := e.run(args...)
				want := tc.errLine
				if changesSomething(args) {
					want += "; nothing was changed"
				}
				if code != 1 || out != "" {
					t.Errorf("%v: exit %d, stdout %q\n%s", args, code, out, errb)
				}
				if !strings.HasPrefix(unfold(errb), want+"\n"+tc.hint+"\n") {
					t.Errorf("%v: stderr\n%s\nwant %q then %q", args, errb, want, tc.hint)
				}
				if !strings.HasSuffix(errb, tc.hint+"\n") {
					t.Errorf("%v: stderr does not end with %q:\n%s", args, tc.hint, errb)
				}
				noOverrideWords(t, strings.Join(args, " "), out+errb)
				// --json: the same two things in the error object
				jout, jerr, jcode := e.run(append(args, "--json")...)
				var obj struct{ Error, Hint string }
				if err := json.Unmarshal([]byte(jout), &obj); err != nil || jcode != 1 {
					t.Fatalf("%v --json: exit %d, stdout %q, stderr %q: %v", args, jcode, jout, jerr, err)
				}
				if obj.Error+"\n" != strings.TrimPrefix(want, "error: ")+"\n" || "hint: "+obj.Hint != tc.hint {
					t.Errorf("%v --json: %+v, want %q and %q", args, obj, want, tc.hint)
				}
				noOverrideWords(t, "json "+strings.Join(args, " "), jout+jerr)
			}
		})
	}
}

// The text never passes 80 columns, except a hint line; a long address with the note stays whole on a line of its own.
func TestServerAddressFoldsAt80(t *testing.T) {
	long := "nats://a-host-name-that-is-rather-long.eu-west.internal.example.com:4222"
	for _, args := range [][]string{{"status"}, {"endpoint", "create", "alice.dev.bob"}, {"endpoint", "reissue", "alice.dev.x"}} {
		e := addrEnv(t, long)
		_, errb, code := e.run(args...)
		if code != 1 {
			t.Fatalf("%v: exit %d", args, code)
		}
		for _, l := range strings.Split(strings.TrimRight(errb, "\n"), "\n") {
			// only the hint, and the long address standing by itself, may pass 80
			if utf8.RuneCountInString(l) > 80 && !strings.HasPrefix(l, "hint: ") && strings.TrimSpace(strings.TrimPrefix(l, "error: ")) != long {
				t.Errorf("%v: line over 80 columns: %q", args, l)
			}
		}
		if !strings.Contains(strings.Join(strings.Fields(errb), " "), long+" is not encrypted") {
			t.Errorf("%v: %s", args, errb)
		}
	}
}

// doctor says it on its server row, and the one hint is the same.
func TestServerAddressDoctorRow(t *testing.T) {
	for _, tc := range addrCases {
		e := addrEnv(t, tc.server)
		out, errb, code := e.run("doctor")
		row := "server     FAIL  " + strings.TrimPrefix(tc.errLine, "error: ")
		if code != 1 || !strings.Contains(unfold(out), row) || !strings.HasSuffix(errb, tc.hint+"\n") {
			t.Errorf("%s: doctor exit %d\n%s\n%s\nwant row %q and %q", tc.name, code, out, errb, row, tc.hint)
		}
		noOverrideWords(t, "doctor "+tc.name, out+errb)
		jout, _, jcode := e.run("doctor", "--json")
		var rep struct {
			Checks []struct{ Name, State, Detail, Fix string }
		}
		if err := json.Unmarshal([]byte(jout), &rep); err != nil || jcode != 1 {
			t.Fatalf("%s: doctor --json exit %d: %v\n%s", tc.name, jcode, err, jout)
		}
		found := false
		for _, c := range rep.Checks {
			if c.Name != "server" {
				continue
			}
			found = true
			if c.State != "fail" || c.Detail != strings.TrimPrefix(tc.errLine, "error: ") || c.Fix != strings.TrimPrefix(tc.hint, "hint: ") {
				t.Errorf("%s: doctor --json server row %+v", tc.name, c)
			}
		}
		if !found {
			t.Errorf("%s: no server row:\n%s", tc.name, jout)
		}
	}
}

// The server given with --server is read the same way as the one in the environment.
func TestServerAddressFromFlag(t *testing.T) {
	e := addrEnv(t, "tls://ok.example.com:4222")
	_, errb, code := e.run("--server", "notaurl", "status")
	if code != 1 || errb != "error: notaurl is not a server address\nhint: use tls://host:4222\n" {
		t.Errorf("exit %d\n%s", code, errb)
	}
}

// init names its servers in the setup file; a bad one is said in the same two lines, with the note.
func TestServerAddressInit(t *testing.T) {
	a := newIniter(t, newApplyEnv(t))
	a.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = ""
	a.refuses(1, []string{"error: notaurl is not a server address; nothing was changed", "hint: use tls://host:4222"}, map[string]any{"servers": []string{"notaurl"}})
	a.refuses(1, []string{"error: nats://192.0.2.1:4222 is not encrypted; nothing was changed", "hint: use tls://192.0.2.1:4222"}, map[string]any{"servers": []string{"nats://192.0.2.1:4222"}})
}

// With --dry-run init changes nothing in any case, so the note is not added.
func TestServerAddressInitDryRun(t *testing.T) {
	a := newIniter(t, newApplyEnv(t))
	a.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = ""
	a.vals["servers"] = []string{"notaurl"}
	_, errb, code := a.init("--dry-run")
	if code != 1 || errb != "error: notaurl is not a server address\nhint: use tls://host:4222\n" {
		t.Errorf("exit %d\n%s", code, errb)
	}
}

// A password that is not percent-encoded and holds a comma cuts the list inside the password: no verb names a piece.
func TestServerAddressNeverNamesAPieceOfAPassword(t *testing.T) {
	for _, server := range []string{
		"nats://alice:FAKE,PW@h.invalid:4222",
		"tls://alice:FAKE,PW@h.invalid:4222",
		"tls://alice:FAKE,nats://PW@h.invalid:4222",
		"tls://alice:FAKE,PIECE:x,PW@h.invalid:4222",
		"tls://alice:FAKE,foo://PIECE,PW@h.invalid:4222",
	} {
		for _, skip := range []string{"", "1"} {
			e := addrEnv(t, server)
			e.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = skip
			for _, args := range [][]string{{"status"}, {"doctor"}, {"endpoint", "list"}, {"endpoint", "show", "alice.dev.x"}, {"endpoint", "create", "alice.dev.bob"}, {"endpoint", "reissue", "alice.dev.x"}, {"endpoint", "renew", "alice.dev.x"}, {"endpoint", "delete", "alice.dev.x", "--yes"}, {"endpoint", "set", "alice.dev.x", "role=writer"}, {"endpoint", "suspend", "alice.dev.x"}, {"limits", "apply"}} {
				for _, js := range []bool{false, true} {
					if js {
						args = append(args, "--json")
					}
					out, errb, code := e.run(args...)
					all := out + errb
					if code != 1 || strings.Contains(all, "FAKE") || strings.Contains(all, "PIECE") || strings.Contains(all, "PW") {
						t.Errorf("%s skip=%q %v: exit %d\n%s", server, skip, args, code, all)
					}
					if skip == "" && !strings.Contains(unfold(all), "percent-encode a password") {
						t.Errorf("%s %v: does not say what to do\n%s", server, args, all)
					}
				}
			}
		}
	}
}

// doctor judges every server of the list, not only those before the first good one.
func TestDoctorRefusesALaterUnsupportedScheme(t *testing.T) {
	e := addrEnv(t, "")
	e.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = "1"
	e.env["MASH_SERVER"] = e.srv.ClientURL() + ",foo://h.example.com:4222"
	out, errb, code := e.run("doctor")
	if code != 1 || !strings.Contains(unfold(out), `server     FAIL  unsupported scheme "foo" for "h.example.com"`) {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
}

// A list with a user in it is checked too: a bad port is refused, and no entry is named.
func TestServerAddressBadEntryBesideAUser(t *testing.T) {
	e := addrEnv(t, "tls://a.example.com:99999,tls://user:Zq7secret@b.example.com:4222")
	out, errb, code := e.run("status")
	if code != 1 || out != "" || strings.Join(strings.Fields(errb), " ") != "error: an address in the server list is not a server address hint: take the user and password out, or percent-encode the password; each address is tls://host:4222" {
		t.Errorf("exit %d, stdout %q\n%s", code, out, errb)
	}
}

// A mixed WebSocket list with a user: the unnamed plain refusal says wss:// too, and no entry is named.
func TestServerAddressPlainWebSocketBesideAUser(t *testing.T) {
	e := addrEnv(t, "ws://a.example.com:8080,wss://user:Zq7secret@b.example.com:443")
	out, errb, code := e.run("status")
	if code != 1 || out != "" || strings.Join(strings.Fields(errb), " ") != "error: refusing a plain connection to an address in the server list hint: use tls:// (wss:// for WebSocket) for all; percent-encode a password" {
		t.Errorf("exit %d, stdout %q\n%s", code, out, errb)
	}
	for _, line := range strings.Split(errb, "\n") {
		if len(line) >= 80 {
			t.Errorf("%d columns: %s", len(line), line)
		}
	}
	if strings.Contains(out+errb, "Zq7secret") {
		t.Errorf("carries the password:\n%s%s", out, errb)
	}
}

// A bad entry after the last @ cannot be a piece of a password: it is named, and the password is not shown.
func TestServerAddressBadEntryAfterAUser(t *testing.T) {
	e := addrEnv(t, "tls://user:Zq7secret@b.example.com:4222,tls://a.example.com:99999")
	out, errb, code := e.run("status")
	if code != 1 || out != "" || unfold(errb) != "error: tls://a.example.com:99999 is not a server address\nhint: use tls://host:4222\n" {
		t.Errorf("exit %d, stdout %q\n%s", code, out, errb)
	}
	if strings.Contains(out+errb, "Zq7secret") {
		t.Errorf("carries the password:\n%s%s", out, errb)
	}
}
