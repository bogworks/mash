package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cellwidth"
)

// freshCreds rewrites the join file with new creds for bob.
func (w *joinWorld) freshCreds() joinMaterial {
	w.t.Helper()
	m := newJoinMaterial(w.t, "acme.demo.bob")
	ca := testCAPEM
	w.joinFor("acme.demo.bob.join", m, "acme.demo.bob", &ca)
	return m
}

// baks are the backups of the file of that name in the configuration folder.
func (w *joinWorld) baks(name string) []string {
	w.t.Helper()
	m, err := filepath.Glob(filepath.Join(w.cfg, name+".bak.*"))
	if err != nil {
		w.t.Fatal(err)
	}
	return m
}

// checkBackup wants one backup of name, mode 0600, holding want, and said on stderr.
func (w *joinWorld) checkBackup(errs, name string, want []byte) {
	w.t.Helper()
	baks := w.baks(name)
	if len(baks) != 1 {
		w.t.Fatalf("backups of %s: %v", name, baks)
	}
	if got, err := os.ReadFile(baks[0]); err != nil || !bytes.Equal(got, want) {
		w.t.Errorf("backup of %s: %q, %v", name, got, err)
	}
	if st, err := os.Stat(baks[0]); err != nil || st.Mode().Perm() != 0o600 {
		w.t.Errorf("backup of %s: %v, %v", name, st, err)
	}
	// the line is folded when long, so compare it without the line breaks
	said := "backed up " + filepath.Join(w.cfg, name) + " to " + baks[0]
	if !strings.Contains(strings.Join(strings.Fields(errs), " "), said) {
		w.t.Errorf("stderr %q does not say %q", errs, said)
	}
	for _, l := range strings.Split(errs, "\n") {
		if cellwidth.String(l) > 80 && strings.Contains(l, " to ") {
			w.t.Errorf("line over 80 columns: %q", l)
		}
	}
}

func TestJoinBacksUpARewrittenConfig(t *testing.T) {
	w := newJoinWorld(t)
	os.MkdirAll(w.cfg, 0o700)
	old := []byte(`{"owner":"acme"}`)
	cfgPath := filepath.Join(w.cfg, "config.json")
	os.WriteFile(cfgPath, old, 0o644)
	r := w.run("join", "acme.demo.bob.join", "--dry-run")
	if r.code != 0 || r.errs != "" || len(w.baks("config.json")) != 0 {
		t.Fatalf("--dry-run: %+v", r)
	}
	r = w.run("join", "acme.demo.bob.join", "--json")
	if r.code != 0 || r.out != `{"endpoint":"acme.demo.bob","dry_run":false}`+"\n" {
		t.Fatalf("%+v", r)
	}
	w.checkBackup(r.errs, "config.json", old)
	if len(w.baks("acme.demo.bob.creds")) != 0 {
		t.Error("new creds were backed up")
	}
}

func TestJoinReplaceKeepsTheOldCreds(t *testing.T) {
	w := newJoinWorld(t)
	if r := w.run("join", "acme.demo.bob.join"); r.code != 0 || r.errs != "" {
		t.Fatal(r)
	}
	fresh := w.freshCreds()
	r := w.run("join", "acme.demo.bob.join", "--replace")
	if r.code != 0 || r.out != "Joined as acme.demo.bob\n" {
		t.Fatalf("%+v", r)
	}
	w.checkBackup(r.errs, "acme.demo.bob.creds", w.m.creds)
	if got, _ := os.ReadFile(w.credsFile()); !bytes.Equal(got, fresh.creds) {
		t.Error("the creds were not replaced")
	}
	if len(w.baks("config.json")) != 0 {
		t.Error("an unchanged config.json was backed up")
	}
	w.noJoinLeftovers()

	// the same creds again: nothing is written and nothing is backed up
	before, _ := os.Stat(w.credsFile())
	r = w.run("join", "acme.demo.bob.join", "--replace")
	after, _ := os.Stat(w.credsFile())
	if r.code != 0 || r.errs != "" || !os.SameFile(before, after) || len(w.baks("acme.demo.bob.creds")) != 1 {
		t.Errorf("same creds: %+v, %v", r, w.baks("acme.demo.bob.creds"))
	}
}

func TestJoinResumedWithTheSameCredsMakesNoCredsBackup(t *testing.T) {
	for _, args := range [][]string{{"join", "acme.demo.bob.join"}, {"join", "acme.demo.bob.join", "--replace"}} {
		w := newJoinWorld(t)
		w.halfDone(true, true)
		r := w.run(args...)
		if r.code != 0 || r.errs != "" || len(w.baks("acme.demo.bob.creds")) != 0 || len(w.baks("config.json")) != 0 {
			t.Errorf("%v: %+v", args, r)
		}
	}
}

// A join that fails and is rolled back leaves the files as they were, no backup and no line about one.
func TestJoinRolledBackLeavesNoBackup(t *testing.T) {
	for _, suffix := range []string{"ca.pem", "config.json"} {
		t.Run(suffix, func(t *testing.T) {
			w := newJoinWorld(t)
			w.halfDone(true, true)
			old := []byte(`{"owner":"acme"}`)
			os.WriteFile(filepath.Join(w.cfg, "config.json"), old, 0o600)
			w.freshCreds()
			before := treeSnapshot(t, w.cfg)
			failJoinSteps(t, suffix, "")
			r := w.run("join", "acme.demo.bob.join", "--replace")
			if r.code != 1 || !strings.Contains(r.errs, "nothing was installed") || strings.Contains(r.errs, "backed up") {
				t.Errorf("%+v", r)
			}
			if got := treeSnapshot(t, w.cfg); got != before {
				t.Errorf("folder changed:\n%s\nwas:\n%s", got, before)
			}
		})
	}
}

// A backup that cannot be made stops the join before anything is replaced, and the copy already made goes again.
func TestJoinWithACredsFileItCannotCopyChangesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 0000 file")
	}
	w := newJoinWorld(t)
	os.MkdirAll(w.cfg, 0o700)
	os.WriteFile(filepath.Join(w.cfg, "config.json"), []byte(`{"owner":"acme"}`), 0o600)
	os.WriteFile(w.credsFile(), []byte("old creds"), 0o600)
	os.Chmod(w.credsFile(), 0)
	r := w.run("join", "acme.demo.bob.join", "--replace")
	if r.code != 1 || !strings.Contains(r.errs, "nothing was installed") || strings.Contains(r.errs, "backed up") {
		t.Errorf("%+v", r)
	}
	if len(w.baks("config.json")) != 0 || len(w.baks("acme.demo.bob.creds")) != 0 {
		t.Error("a backup was left")
	}
	if got, _ := os.ReadFile(filepath.Join(w.cfg, "config.json")); string(got) != `{"owner":"acme"}` {
		t.Errorf("config.json: %q", got)
	}
	os.Chmod(w.credsFile(), 0o600)
	if got, _ := os.ReadFile(w.credsFile()); string(got) != "old creds" {
		t.Errorf("creds: %q", got)
	}
	w.noJoinLeftovers()
}
