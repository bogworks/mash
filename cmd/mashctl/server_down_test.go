package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// A server that does not answer reads the same in every mashctl verb: `error: the server at <url> did not answer`
// and `hint: mashctl doctor` on stderr, exit 1. status keeps its verdict line on stdout and, as the rule "Where a hint
// is printed" says, its hint on stderr; doctor's server row has the same words.
const downURL = "tls://127.0.0.1:1" // nothing listens on port 1

func downEnv(t *testing.T) *fleetEnv {
	t.Helper()
	h := newFleetEnv(t)
	h.env["MASH_SERVER"] = downURL
	delete(h.env, "MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION")
	return h
}

// specNextText is the text of the x-output-next case of the command at path ("status", "doctor", "endpoint list") in
// spec/mashctl.json, with the specification's address replaced by the one the test uses.
func specNextText(t *testing.T, path, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "spec", "mashctl.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct{ Command confCmd }
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var found string
	confWalk(m.Command, func(p string, c confCmd) {
		if p != path {
			return
		}
		for _, md := range c.Metadata {
			if md.Name != "x-output-next" {
				continue
			}
			var cases []struct{ Case, Text string }
			if err := json.Unmarshal(md.Value, &cases); err != nil {
				t.Fatal(err)
			}
			for _, cs := range cases {
				if cs.Case == name {
					found = cs.Text
				}
			}
		}
	})
	if found == "" {
		t.Fatalf("no x-output-next case %q on %q", name, path)
	}
	return strings.ReplaceAll(found, "tls://localhost:4222", downURL)
}

func TestServerDownEndpointList(t *testing.T) {
	h := downEnv(t)
	want := specNextText(t, "endpoint list", "Cannot reach the server") + "\n"
	for _, args := range [][]string{{"endpoint", "list"}, {"endpoint", "show", "acme.demo.bob"}, {"endpoint", "suspend", "acme.demo.bob"}} {
		out, errb, code := h.run(args...)
		if code != 1 || out != "" || errb != want {
			t.Errorf("%v: %d %q %q, want stderr %q", args, code, out, errb, want)
		}
	}
	out, errb, code := h.run("endpoint", "list", "--json")
	var j struct{ Error, Hint string }
	if err := json.Unmarshal([]byte(out), &j); err != nil || code != 1 || errb != "" ||
		j.Error != "the server at "+downURL+" did not answer" || j.Hint != "mashctl doctor" {
		t.Errorf("--json: %d %v %q %q", code, err, out, errb)
	}
}

func TestServerDownPasswordIsMasked(t *testing.T) {
	h := downEnv(t)
	h.env["MASH_SERVER"] = "tls://bob:hunter2@127.0.0.1:1"
	out, errb, code := h.run("endpoint", "list")
	if code != 1 || strings.Contains(out+errb, "hunter2") || !strings.HasPrefix(errb, "error: the server at tls://") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
}

func TestServerDownDoctor(t *testing.T) {
	h := downEnv(t)
	want := specNextText(t, "doctor", "Server not answering")
	out, errb, code := h.run("doctor")
	// the row's fix is printed on stderr; the rows and the count are the case
	if code != 1 || strings.TrimRight(out, "\n") != want {
		t.Fatalf("%d %q %q, want %q", code, out, errb, want)
	}
}

func TestServerDownStatus(t *testing.T) {
	h := downEnv(t)
	out, errb, code := h.run("status")
	if want := downURL + ": not ok: the server did not answer\n"; code != 1 || out != want || errb != "hint: mashctl doctor\n" {
		t.Fatalf("status: %d %q %q", code, out, errb)
	}
}

// A creds file that cannot be read is said by its path, on one line, not by the operating system's words.
func TestServerDownUnreadableCreds(t *testing.T) {
	h := downEnv(t)
	h.env["MASH_ADMIN_CREDS"] = "/nonexistent"
	want := specNextText(t, "status", "The creds file cannot be read")
	want = strings.ReplaceAll(want, "tls://localhost:4222", downURL)
	out, errb, code := h.run("status")
	if got := strings.TrimRight(out, "\n") + "\n" + strings.TrimRight(errb, "\n"); code != 1 || got != want {
		t.Fatalf("status: %d %q %q, want %q", code, out, errb, want)
	}
	_, errb, code = h.run("endpoint", "list")
	if code != 1 || errb != "error: cannot read /nonexistent\n" {
		t.Fatalf("endpoint list: %d %q", code, errb)
	}
}

// Every new line fits 80 columns: the texts of the spec cases and the lines printed for the cases above.
func TestServerDownLinesFit80Columns(t *testing.T) {
	h := downEnv(t)
	var all []string
	for _, c := range [][2]string{{"status", "The creds file cannot be read"}, {"doctor", "Server not answering"}, {"endpoint list", "Cannot reach the server"}} {
		all = append(all, specNextText(t, c[0], c[1]))
	}
	for _, args := range [][]string{{"status"}, {"doctor"}, {"endpoint", "list"}, {"endpoint", "show", "acme.demo.bob"}} {
		out, errb, _ := h.run(args...)
		all = append(all, out, errb)
	}
	h.env["MASH_ADMIN_CREDS"] = "/nonexistent"
	for _, args := range [][]string{{"status"}, {"endpoint", "list"}} {
		out, errb, _ := h.run(args...)
		all = append(all, out, errb)
	}
	for _, s := range all {
		for _, l := range strings.Split(s, "\n") {
			if n := utf8.RuneCountInString(l); n > 80 {
				t.Errorf("%d columns: %q", n, l)
			}
		}
	}
}
