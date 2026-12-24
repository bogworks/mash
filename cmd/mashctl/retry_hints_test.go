package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// An unreadable CA file is not the server's fault: the command to run again keeps --server and asks for another --ca.
func TestCreateHintForAnUnreadableCAKeepsTheServer(t *testing.T) {
	h := newFleetEnv(t)
	dir := t.TempDir()
	server, jf := h.env["MASH_SERVER"], filepath.Join(dir, "b.join")
	missing := filepath.Join(dir, "missing.pem")
	for _, extra := range [][]string{{"--ca", missing}, nil} {
		h.env["MASH_CA"] = ""
		if extra == nil {
			h.env["MASH_CA"] = missing
		}
		args := append([]string{"--server", server, "endpoint", "create", ad("b").String(), "--out", jf}, extra...)
		so, se, code := h.run(args...)
		want := "hint: mashctl endpoint create " + ad("b").String() + " --out " + shellQuote(jf) + " --server " + shellQuote(server) + " --ca PATH\n"
		if code != 1 || so != "" || !strings.Contains(se, "cannot read the CA file") || !strings.HasSuffix(se, want) {
			t.Errorf("%v: %d %q %q, want %q", extra, code, so, se, want)
		}
	}
}

// doctor's hint is a command: a "; " in the config folder's name does not fold it.
func TestDoctorHintWithASemicolonInAPathStaysOnOneLine(t *testing.T) {
	fix := "mashctl endpoint delete o.g.b --config-dir '/c/a; " + strings.Repeat("d", 60) + "'"
	rep := doctorReport{Checks: []doctorCheck{}}
	rep.add("endpoints", stateFail, "broken", fix)
	var out, hint strings.Builder
	rep.writeText(&out, &hint)
	if want := "hint: " + fix + "\n"; hint.String() != want {
		t.Errorf("got %q, want %q", hint.String(), want)
	}
}
