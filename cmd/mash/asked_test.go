package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// `mash send` and the send tool note what they asked in the one folder serve reads (ADR 0294): blockers, questions and
// tasks, under the number the recipient's inbox gave them. A result, and a question sent as fyi, leave nothing.
func TestSendsFromTheCLIAndTheToolNoteWhatTheyAsked(t *testing.T) {
	w := newWorld(t, "a", "b")
	state := filepath.Join(t.TempDir(), "state")
	w.env["b"]["MASH_STATE_DIR"] = state
	cli := func(args ...string) {
		t.Helper()
		if out, code := w.cli(t, "b", append([]string{"send", tTo("a")}, args...)...); code != 0 {
			t.Fatalf("send %v: %d %s", args, code, out)
		}
	}
	cli("one")                                        // 1: a task
	cli("--kind", "result", "two")                    // 2
	cli("--kind", "question", "--reply-to", "1", "k") // 3: sent as fyi
	s := startServe(t, w.env["b"])
	s.initialize(t)
	for i, args := range []string{ // 4 and 5
		`{"address":"o.dev.a","message":"which one?","kind":"question"}`,
		`{"address":"o.dev.a","message":"done","kind":"result"}`,
	} {
		if r := s.call(t, 10+i, "send", args); r["isError"] == true {
			t.Fatalf("send %s: %s", args, resultText(r))
		}
	}
	dirs, err := filepath.Glob(filepath.Join(state, "spool", "*", "*", "asked"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("folders %v %v, want one", dirs, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dirs[0]), "drained")); err != nil {
		t.Fatalf("the notes are not in serve's own spool folder: %v", err)
	}
	des, err := os.ReadDir(dirs[0])
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range des {
		got = append(got, d.Name())
	}
	if want := []string{"o_dev_a@1", "o_dev_a@4"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("notes %v, want %v", got, want)
	}
}
