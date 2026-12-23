//go:build policy

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// policy show, explain, plan and apply say a bad or plain server address in the two lines every verb says, in text and in
// --json, with the exit code of the other verbs, and never in the words of the override.
func TestPolicyServerAddressSaysWhatIsWrong(t *testing.T) {
	cases := []addrCase{
		{"bad address", "foo bar", "error: foo bar is not a server address", "hint: use tls://host:4222"},
		{"plain nats", "nats://host:4222", "error: nats://host:4222 is not encrypted", "hint: use tls://host:4222"},
		{"plain, password", "nats://alice:s3cret@host:4222", "error: nats://***@host:4222 is not encrypted", "hint: use tls://host:4222"},
		{"list names the bad one", "tls://a.example.com:4222,foo bar", "error: foo bar is not a server address", "hint: use tls://host:4222"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newShowEnv(t, true)
			e.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = ""
			e.env["MASH_SERVER"] = tc.server
			file := filepath.Join(t.TempDir(), "policy.json")
			body := `{ "schema": "mash.groups/1", "owner": "o", "rules": [ { "verbs": ["mail"], "from": "ops", "to": "dev" } ], "exceptions": [] }`
			if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"policy", "show"}, {"policy", "plan", file}, {"policy", "apply", file}, {"policy", "apply", file, "--dry-run"}, {"policy", "apply", file, "--expect-generation", "1"}, {"policy", "explain", "o.dev.x", "o.dev.y"}, {"policy", "apply", "--finish"}, {"policy", "apply", "--finish", "--dry-run"}} {
				want := tc.errLine // the state is read before anything is changed, so no note
				if args[len(args)-1] == "--finish" {
					want += "; nothing was changed"
				}
				out, errb, code := e.run(args...)
				if code != 1 || out != "" {
					t.Errorf("%v: exit %d, stdout %q\n%s", args, code, out, errb)
				}
				if !strings.HasPrefix(unfold(errb), want+"\n"+tc.hint+"\n") || !strings.HasSuffix(errb, tc.hint+"\n") {
					t.Errorf("%v: stderr\n%s\nwant %q then %q", args, errb, want, tc.hint)
				}
				noOverrideWords(t, strings.Join(args, " "), out+errb)
				jout, jerr, jcode := e.run(append(args, "--json")...)
				var obj struct{ Error, Hint string }
				if err := json.Unmarshal([]byte(jout), &obj); err != nil || jcode != 1 {
					t.Fatalf("%v --json: exit %d, stdout %q, stderr %q: %v", args, jcode, jout, jerr, err)
				}
				if obj.Error != strings.TrimPrefix(want, "error: ") || "hint: "+obj.Hint != tc.hint {
					t.Errorf("%v --json: %+v, want %q and %q", args, obj, want, tc.hint)
				}
				noOverrideWords(t, "json "+strings.Join(args, " "), jout+jerr)
			}
		})
	}
}

// A password that is not percent-encoded and holds a comma cuts the list inside the password: no policy verb names a
// piece of it.
func TestPolicyNeverNamesAPieceOfAServerPassword(t *testing.T) {
	e := newShowEnv(t, true)
	e.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = ""
	e.env["MASH_SERVER"] = "tls://alice:FAKE,PIECE:x,PW@h.example.com:4222"
	file := filepath.Join(t.TempDir(), "policy.json")
	body := `{ "schema": "mash.groups/1", "owner": "o", "rules": [ { "verbs": ["mail"], "from": "ops", "to": "dev" } ], "exceptions": [] }`
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"policy", "show"}, {"policy", "plan", file}, {"policy", "apply", file}, {"policy", "explain", "o.dev.x", "o.dev.y"}, {"policy", "apply", "--finish"}} {
		for _, a := range [][]string{args, append(args[:len(args):len(args)], "--json")} {
			out, errb, code := e.run(a...)
			all := out + errb
			if code != 1 || strings.Contains(all, "FAKE") || strings.Contains(all, "PIECE") || strings.Contains(all, "PW") {
				t.Errorf("%v: exit %d\n%s", a, code, all)
			}
			if !strings.Contains(unfold(all), "percent-encode a password") {
				t.Errorf("%v: does not say what to do\n%s", a, all)
			}
		}
	}
}

// show and plan say the list error that names no entry in the same two parts, in text and in --json.
func TestPolicyServerAddressBadEntryBesideAUser(t *testing.T) {
	e := newShowEnv(t, true)
	e.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = ""
	e.env["MASH_SERVER"] = "tls://a.example.com:99999,tls://user:Zq7secret@b.example.com:4222"
	file := filepath.Join(t.TempDir(), "policy.json")
	body := `{ "schema": "mash.groups/1", "owner": "o", "rules": [ { "verbs": ["mail"], "from": "ops", "to": "dev" } ], "exceptions": [] }`
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	const why = "an address in the server list is not a server address"
	const hint = "take the user and password out, or percent-encode the password; each address is tls://host:4222"
	for _, args := range [][]string{{"policy", "show"}, {"policy", "plan", file}} {
		out, errb, code := e.run(args...)
		if code != 1 || out != "" || strings.Join(strings.Fields(errb), " ") != "error: "+why+" hint: "+hint || !strings.Contains(errb, "\nhint: ") {
			t.Errorf("%v: exit %d, stdout %q\n%s", args, code, out, errb)
		}
		jout, jerr, jcode := e.run(append(args, "--json")...)
		var obj struct{ Error, Hint string }
		if err := json.Unmarshal([]byte(jout), &obj); err != nil || jcode != 1 {
			t.Fatalf("%v --json: exit %d, stdout %q, stderr %q: %v", args, jcode, jout, jerr, err)
		}
		if obj.Error != why || obj.Hint != hint {
			t.Errorf("%v --json: %+v", args, obj)
		}
		if strings.Contains(out+errb+jout+jerr, "Zq7secret") {
			t.Errorf("%v: carries the password:\n%s%s%s%s", args, out, errb, jout, jerr)
		}
	}
}
