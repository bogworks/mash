package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/credswap"
	"github.com/bogworks/mash/internal/joinfile"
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
		cfg, ca := w.halfDone(true, true)
		before, _ := os.Stat(w.credsFile())
		r := w.run(args...)
		if r.code != 0 || r.errs != "" || len(w.baks("acme.demo.bob.creds")) != 0 || len(w.baks("config.json")) != 0 {
			t.Errorf("%v: %+v", args, r)
		}
		for name, want := range map[string][]byte{"config.json": cfg, "ca.pem": ca} {
			if got, err := os.ReadFile(filepath.Join(w.cfg, name)); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%v: %s: %q, %v", args, name, got, err)
			}
		}
		if after, err := os.Stat(w.credsFile()); err != nil || !os.SameFile(before, after) {
			t.Errorf("%v: the creds file was written: %v", args, err)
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
			w.keptLock()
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

// A --replace that fails and is rolled back has a file at the creds path at every moment: a running endpoint never
// finds it missing (ADR 0316).
func TestJoinRollbackKeepsAFileAtTheCredsPath(t *testing.T) {
	for _, suffix := range []string{"ca.pem", "config.json"} {
		t.Run(suffix, func(t *testing.T) {
			w := newJoinWorld(t)
			w.halfDone(true, true)
			w.freshCreds()
			failJoinSteps(t, suffix, "")
			rename, link, remove := joinRename, joinLink, joinRemove
			present := func(after string) {
				if _, err := os.Lstat(w.credsFile()); err != nil {
					t.Errorf("no creds file after %s", after)
				}
			}
			joinRename = func(from, to string) error {
				defer present("rename " + from + " " + to)
				return rename(from, to)
			}
			joinLink = func(from, to string) error {
				defer present("link " + from + " " + to)
				return link(from, to)
			}
			joinRemove = func(p string) error {
				defer present("remove " + p)
				return remove(p)
			}
			if r := w.run("join", "acme.demo.bob.join", "--replace"); r.code != 1 || !strings.Contains(r.errs, "nothing was installed") {
				t.Errorf("%+v", r)
			}
			if got, _ := os.ReadFile(w.credsFile()); !bytes.Equal(got, w.m.creds) {
				t.Error("the old creds are not back")
			}
			w.noJoinLeftovers()
		})
	}
}

// keptLock makes the creds lock a --replace takes, so that a folder snapshot holds it before the run too.
func (w *joinWorld) keptLock() {
	w.t.Helper()
	if err := os.WriteFile(w.credsFile()+".lock", nil, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// squeezed is text with its line breaks and runs of spaces as one space, to compare folded output.
func squeezed(s string) string { return strings.Join(strings.Fields(s), " ") }

// unreadableAt are the ways a creds path holds something that cannot be read.
var unreadableAt = map[string]func(w *joinWorld){
	"mode 0000": func(w *joinWorld) {
		os.WriteFile(w.credsFile(), []byte("old creds"), 0o600)
		if err := os.Chmod(w.credsFile(), 0); err != nil {
			w.t.Fatal(err)
		}
	},
	"dangling link": func(w *joinWorld) {
		if err := os.Symlink(filepath.Join(w.home, "gone"), w.credsFile()); err != nil {
			w.t.Fatal(err)
		}
	},
	"link into a folder that cannot be searched": func(w *joinWorld) {
		closed := filepath.Join(w.home, "closed")
		os.Mkdir(closed, 0o700)
		os.WriteFile(filepath.Join(closed, "creds"), []byte("old creds"), 0o600)
		if err := os.Symlink(filepath.Join(closed, "creds"), w.credsFile()); err != nil {
			w.t.Fatal(err)
		}
		if err := os.Chmod(closed, 0); err != nil {
			w.t.Fatal(err)
		}
		w.t.Cleanup(func() { os.Chmod(closed, 0o700) })
	},
}

// Creds that cannot be read are refused and nothing is changed; the hint moves them aside and joins again.
func TestJoinReplaceRefusesCredsItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 0000 file")
	}
	for name, put := range unreadableAt {
		for _, extra := range [][]string{nil, {"--json"}, {"--dry-run"}} {
			t.Run(name+strings.Join(extra, ""), func(t *testing.T) {
				w := newJoinWorld(t)
				os.MkdirAll(w.cfg, 0o700)
				os.WriteFile(filepath.Join(w.cfg, "config.json"), []byte(`{"owner":"acme"}`), 0o600)
				put(w)
				w.keptLock()
				before, _ := os.Lstat(w.credsFile())
				names := dirNames(t, w.cfg)
				r := w.run(append([]string{"join", "acme.demo.bob.join", "--replace"}, extra...)...)
				said := squeezed(r.out + r.errs)
				hint := "mv -n " + w.credsFile() + " " + w.credsFile() + ".old && mash join acme.demo.bob.join --replace"
				preview := slices.Contains(extra, "--dry-run")
				if preview {
					hint += " --dry-run"
				}
				if strings.Contains(said, "--dry-run") != preview {
					t.Errorf("a preview's hint is a preview, and no other: %q", said)
				}
				if r.code != 1 || !strings.Contains(said, "cannot read ~/.config/mash/acme.demo.bob.creds") ||
					!strings.Contains(said, hint) || strings.Contains(said, "backed up") {
					t.Fatalf("%+v", r)
				}
				after, err := os.Lstat(w.credsFile())
				if err != nil || !os.SameFile(before, after) || after.Mode() != before.Mode() {
					t.Errorf("creds changed: %v %v", after, err)
				}
				if got := dirNames(t, w.cfg); got != names {
					t.Errorf("folder: %s, was %s", got, names)
				}
				// the hint, done by hand: move the file aside and join again
				if err := os.Rename(w.credsFile(), w.credsFile()+".old"); err != nil {
					t.Fatal(err)
				}
				if r := w.run("join", "acme.demo.bob.join", "--replace"); r.code != 0 {
					t.Errorf("after the move: %+v", r)
				}
			})
		}
	}
}

func dirNames(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return strings.Join(out, " ")
}

// Every hint of a --dry-run that names the join names it as a preview, so that following it installs nothing.
func TestJoinPreviewHintsAreAllPreviews(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(w *joinWorld)
		hint string
	}{
		"already installed": {func(w *joinWorld) {
			if r := w.run("join", "acme.demo.bob.join"); r.code != 0 {
				w.t.Fatal(r)
			}
		}, "mash join acme.demo.bob.join --replace --dry-run"},
		"another server": {func(w *joinWorld) {
			os.MkdirAll(w.cfg, 0o700)
			os.WriteFile(filepath.Join(w.cfg, "config.json"), []byte(`{"servers":["tls://other:4222"]}`), 0o600)
		}, "mash join acme.demo.bob.join --config-dir <another folder> --dry-run"},
		"a server and no endpoint": {func(w *joinWorld) {
			os.MkdirAll(w.cfg, 0o700)
			os.WriteFile(filepath.Join(w.cfg, "config.json"), []byte(`{"servers":["tls://myserver:4222"]}`), 0o600)
		}, "mash join acme.demo.bob.join --config-dir <folder> --dry-run"},
		"no seed": {func(w *joinWorld) {
			writeJoin(w.t, "acme.demo.bob.join", joinfile.File{MashJoin: 1, Address: "acme.demo.bob", Servers: []string{"tls://myserver:4222"}, UserJWT: w.m.token})
		}, "mash join acme.demo.bob.join --key <your seed file> --dry-run"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newJoinWorld(t)
			tc.set(w)
			r := w.run("join", "acme.demo.bob.join", "--dry-run")
			if r.code != 1 || !strings.Contains(squeezed(r.errs), "hint: "+tc.hint) {
				t.Errorf("%+v", r)
			}
		})
	}
}

// A link that leads nowhere is not "nothing there": the join stops and keeps it.
func TestJoinStopsAtALinkThatLeadsNowhere(t *testing.T) {
	for _, name := range []string{"config.json", "ca.pem"} {
		for _, extra := range [][]string{nil, {"--replace"}, {"--dry-run"}} {
			t.Run(name+strings.Join(extra, ""), func(t *testing.T) {
				w := newJoinWorld(t)
				os.MkdirAll(w.cfg, 0o700)
				at := filepath.Join(w.cfg, name)
				gone := filepath.Join(w.home, "gone")
				if err := os.Symlink(gone, at); err != nil {
					t.Fatal(err)
				}
				r := w.run(append([]string{"join", "acme.demo.bob.join"}, extra...)...)
				if r.code != 1 || !strings.Contains(squeezed(r.errs), "cannot read ~/.config/mash/"+name) {
					t.Errorf("%+v", r)
				}
				if got, err := os.Readlink(at); err != nil || got != gone {
					t.Errorf("the link changed: %q %v", got, err)
				}
				if got := dirNames(t, w.cfg); got != name {
					t.Errorf("folder: %s", got)
				}
			})
		}
	}
}

// lockedBy takes the flock of path as a renewal does, and returns the release.
func lockedBy(t *testing.T, path string) (release func(), ok bool) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, false
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, true
}

// A --replace while another writer holds the creds lock, or the lock of the file a creds link leads to, changes
// nothing and says so.
func TestJoinReplaceWaitsForTheCredsLock(t *testing.T) {
	defer credswap.SetLockWaitForTest(100 * time.Millisecond)()
	for _, link := range []bool{false, true} {
		t.Run(fmt.Sprint("link ", link), func(t *testing.T) {
			w := newJoinWorld(t)
			if r := w.run("join", "acme.demo.bob.join"); r.code != 0 {
				t.Fatal(r)
			}
			held := w.credsFile()
			if link {
				held = filepath.Join(w.home, "real.creds")
				if err := os.Rename(w.credsFile(), held); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(held, w.credsFile()); err != nil {
					t.Fatal(err)
				}
			}
			w.freshCreds()
			w.keptLock()
			release, ok := lockedBy(t, held+".lock")
			if !ok {
				t.Fatal("cannot lock")
			}
			defer release()
			before := treeSnapshot(t, w.cfg)
			r := w.run("join", "acme.demo.bob.join", "--replace")
			if r.code != 1 || !strings.Contains(squeezed(r.errs), "locked by another writer; nothing was changed") {
				t.Errorf("%+v", r)
			}
			if got := treeSnapshot(t, w.cfg); got != before {
				t.Errorf("folder changed:\n%s\nwas:\n%s", got, before)
			}
			if got, _ := os.ReadFile(held); !bytes.Equal(got, w.m.creds) {
				t.Error("the creds changed")
			}
		})
	}
}

// The creds lock is held from before the backup to the end of the run, and through a rollback.
func TestJoinReplaceHoldsTheCredsLock(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprint("fails ", fails), func(t *testing.T) {
			w := newJoinWorld(t)
			w.halfDone(true, true)
			w.freshCreds()
			old, oldCopy := joinRename, joinBackupCopy
			t.Cleanup(func() { joinRename, joinBackupCopy = old, oldCopy })
			free := func(when string) {
				if release, ok := lockedBy(t, w.credsFile()+".lock"); ok {
					release()
					t.Errorf("the creds lock was free %s", when)
				}
			}
			copied, placed := false, false
			joinBackupCopy = func(path string) (string, error) {
				copied = true
				free("before the backup copy")
				return oldCopy(path)
			}
			joinRename = func(from, to string) error {
				switch {
				case strings.HasSuffix(to, "config.json"):
					free("at the config.json step")
					if fails {
						return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("injected failure")}
					}
				case to == w.credsFile() && strings.Contains(from, ".join-backup-"):
					free("in the rollback")
				case to == w.credsFile():
					placed = true
					free("before the creds are put in place")
				}
				return old(from, to)
			}
			if r := w.run("join", "acme.demo.bob.join", "--replace"); (r.code != 0) != fails {
				t.Fatalf("%+v", r)
			}
			if !copied || !placed {
				t.Errorf("not looked at: backup copy %v, creds put in place %v", copied, placed)
			}
			release, ok := lockedBy(t, w.credsFile()+".lock")
			if !ok {
				t.Fatal("the creds lock was not released")
			}
			release()
		})
	}
}

// Creds damaged past decoding, the seed intact, are still a creds file: saved, then replaced.
func TestJoinReplaceReplacesDamagedCreds(t *testing.T) {
	w := newJoinWorld(t)
	if r := w.run("join", "acme.demo.bob.join"); r.code != 0 {
		t.Fatal(r)
	}
	damaged := bytes.Replace(w.m.creds, []byte("eyJ"), []byte("xxx"), 1)
	if err := os.WriteFile(w.credsFile(), damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	r := w.run("join", "acme.demo.bob.join", "--replace")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	w.checkBackup(r.errs, "acme.demo.bob.creds", damaged)
	if got, err := os.ReadFile(w.credsFile()); err != nil || !bytes.Equal(got, w.m.creds) {
		t.Errorf("the damaged creds were not replaced: %v", err)
	}
}

// Working creds whose markers are indented or labelled otherwise are creds, not a bare private key: saved, then
// replaced.
func TestJoinReplaceReplacesCredsWithOtherMarkers(t *testing.T) {
	for name, edit := range map[string][2]string{
		"indented":       {"-----BEGIN NATS USER JWT", "  -----BEGIN NATS USER JWT"},
		"other label":    {"NATS USER JWT", "USER JWT"},
		"spaced markers": {"-----BEGIN NATS USER JWT-----", "----- BEGIN NATS USER JWT -----"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newJoinWorld(t)
			if r := w.run("join", "acme.demo.bob.join"); r.code != 0 {
				t.Fatal(r)
			}
			old := bytes.ReplaceAll(w.m.creds, []byte(edit[0]), []byte(edit[1]))
			if bytes.Equal(old, w.m.creds) {
				t.Fatal("nothing was edited")
			}
			if err := os.WriteFile(w.credsFile(), old, 0o600); err != nil {
				t.Fatal(err)
			}
			fresh := w.freshCreds()
			r := w.run("join", "acme.demo.bob.join", "--replace")
			if r.code != 0 {
				t.Fatalf("%+v", r)
			}
			w.checkBackup(r.errs, "acme.demo.bob.creds", old)
			if got, _ := os.ReadFile(w.credsFile()); !bytes.Equal(got, fresh.creds) {
				t.Error("the creds were not replaced")
			}
		})
	}
}

// --replace never replaces a private key that is not part of a creds file, and changes nothing when it refuses one.
func TestJoinReplaceRefusesAPrivateKey(t *testing.T) {
	seed := func() []byte {
		kp, err := nkeys.CreateUser()
		if err != nil {
			t.Fatal(err)
		}
		s, err := kp.Seed()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}()
	pq, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	if err != nil {
		t.Fatal(err)
	}
	pqSeed, err := pq.Seed()
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string][]byte{
		"nkey seed":         append(seed, '\n'),
		"post-quantum seed": append(pqSeed, '\n'),
		"PEM key":           []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"),
	} {
		for _, link := range []bool{false, true} {
			for _, extra := range [][]string{nil, {"--json"}, {"--dry-run"}} {
				w := newJoinWorld(t)
				os.MkdirAll(w.cfg, 0o700)
				os.WriteFile(filepath.Join(w.cfg, "config.json"), []byte(`{"owner":"acme"}`), 0o600)
				at := w.credsFile()
				if link {
					at = filepath.Join(w.home, "key")
					if err := os.Symlink(at, w.credsFile()); err != nil {
						t.Fatal(err)
					}
				}
				os.WriteFile(at, key, 0o600)
				w.keptLock()
				before := treeSnapshot(t, w.cfg)
				r := w.run(append([]string{"join", "acme.demo.bob.join", "--replace"}, extra...)...)
				said := strings.Join(strings.Fields(r.out+r.errs), " ")
				if r.code != 1 || !strings.Contains(said, "acme.demo.bob.creds already exists") || strings.Contains(said, "backed up") {
					t.Errorf("%s, link %v, %v: %+v", name, link, extra, r)
				}
				if got, _ := os.ReadFile(at); !bytes.Equal(got, key) {
					t.Errorf("%s: the key changed", name)
				}
				if got := treeSnapshot(t, w.cfg); got != before {
					t.Errorf("%s: folder changed:\n%s\nwas:\n%s", name, got, before)
				}
			}
		}
	}
}
