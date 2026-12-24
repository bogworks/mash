//go:build unix

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/sap"
)

// While another run holds the lock of an output, create and reissue --out change nothing; a dry run takes no lock.
func TestEndpointOutputLockBusy(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	shortLockWait(t, 20*time.Millisecond)
	a := ad("held")
	h.seed(a)
	dir := t.TempDir()
	p := filepath.Join(dir, "h.join")
	holdLock(t, p+".lock")
	before := epSnapshot(t, h, h.dir, dir)
	for _, args := range [][]string{
		{"endpoint", "create", ad("held2").String(), "--out", p},
		{"endpoint", "reissue", a.String(), "--out", p},
	} {
		so, se, code := h.run(args...)
		if code != 1 || so != "" || !strings.Contains(flat(se), "another run that writes") || !strings.Contains(flat(se), "holds the lock") {
			t.Errorf("%v: %d %q %q", args, code, so, se)
		}
		if so, se, code := h.run(append(args, "--dry-run")...); code != 0 {
			t.Errorf("%v dry run: %d %q %q", args, code, so, se)
		}
	}
	if got := epSnapshot(t, h, h.dir, dir); got != before || len(*calls) != 0 {
		t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
	}
}

// A file of the person's at <out>.lock, or behind a link of that name, is locked and never written: not by create, not by
// reissue, and its words are not read as the holder of a lock.
func TestEndpointLeavesAForeignLockFile(t *testing.T) {
	const foreign = "GEM\n  pid=1 host=not-a-holder\n"
	for _, linked := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "link"}[linked], func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			shortLockWait(t, 20*time.Millisecond)
			dir := t.TempDir()
			out := filepath.Join(dir, "Gemfile")
			lock, held := out+".lock", out+".lock"
			if linked {
				held = filepath.Join(dir, "other")
				mustLink(t, held, lock)
			}
			mustWrite(t, held, []byte(foreign))
			a := ad("foreign-lock")
			for _, verb := range []string{"create", "reissue"} {
				if so, se, code := h.run("endpoint", verb, a.String(), "--out", out); code != 0 {
					t.Fatalf("%s: %d %q %q", verb, code, so, se)
				}
				if got := string(mustRead(t, held)); got != foreign {
					t.Errorf("%s changed the file: %q", verb, got)
				}
				if fi, err := os.Lstat(lock); err != nil || (fi.Mode()&os.ModeSymlink != 0) != linked {
					t.Errorf("%s replaced %s: %v", verb, lock, err)
				}
			}
			holdLock(t, lock)
			_, se, code := h.run("endpoint", "reissue", a.String(), "--out", out)
			if code != 1 || !strings.Contains(flat(se), "holds the lock") || strings.Contains(flat(se), "not-a-holder") {
				t.Errorf("held: %d %q", code, se)
			}
		})
	}
}

// A file that only begins like the line mash writes is the person's: it stays as it is, also behind a link, and is not
// read as the holder. A file that is that one line is mash's and is rewritten.
func TestEndpointLockFileRewrittenOnlyWhenItIsMashsLine(t *testing.T) {
	const line = "pid=1 host=old-host start=2\n"
	for _, content := range []string{"pid=1 and my notes", "pid=1 host=h start=2", line + "my notes\n", line + strings.Repeat("x", 600)} {
		for _, linked := range []bool{false, true} {
			dir := t.TempDir()
			lock := filepath.Join(dir, "x.lock")
			held := lock
			if linked {
				held = filepath.Join(dir, "other")
				mustLink(t, held, lock)
			}
			mustWrite(t, held, []byte(content))
			unlock := holdLock(t, lock)
			if got := string(mustRead(t, held)); got != content {
				t.Errorf("linked %v: changed %q to %q", linked, content, got)
			}
			if got := epHeldDetail("x", "y", lock, false); strings.Contains(got, "pid") {
				t.Errorf("read as a holder: %q", got)
			}
			unlock()
		}
	}
	lock := filepath.Join(t.TempDir(), "x.lock")
	mustWrite(t, lock, []byte(line))
	defer holdLock(t, lock)()
	if got := string(mustRead(t, lock)); got == line || !epLockLine.MatchString(got) {
		t.Errorf("mash's own line was not rewritten: %q", got)
	}
}

// The staged seed goes only while the output holds its key: an output that changed during the run leaves the seed, and
// the error says where it is.
func TestEndpointKeepsTheStagedSeedWhenTheOutputChanged(t *testing.T) {
	const newer = "a newer file\n"
	for _, verb := range []string{"create", "reissue"} {
		for _, join := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s join=%v", verb, join), func(t *testing.T) {
				h := newFleetEnv(t)
				fakeRevoke(t, nil)
				fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
				a := ad("seed-kept")
				var args []string
				var out string
				if verb == "create" {
					// A run stopped after its output was written: the rerun finds it finished, until the file changes.
					args, out = stoppedRun(t, h, verb, a, join)
					fakeKeyRevoked(t, func(string) (bool, error) {
						mustWrite(t, out, []byte(newer))
						return false, nil
					})
				} else {
					args, out = []string{"endpoint", verb, a.String()}, h.creds(a)
					if join {
						out = filepath.Join(t.TempDir(), "x.join")
						args = append(args, "--out", out)
					}
					h.seed(a)
					epBeforeVerify = func() { mustWrite(t, out, []byte(newer)) }
					t.Cleanup(func() { epBeforeVerify = nil })
				}
				so, se, code := h.run(args...)
				if code != 1 || so != "" || !strings.Contains(flat(se), "no longer holds") || !strings.Contains(se, ".pending") || strings.Contains(se, "rm ") {
					t.Fatalf("%d %q %q", code, so, se)
				}
				if gone(t, out+".pending") || string(mustRead(t, out)) != newer {
					t.Error("the staged seed was removed or the file changed")
				}
			})
		}
	}
}

// A --public-key rotation whose backup of the output fails says to run the same command again: its marker is beside
// that --out.
func TestEndpointPublicKeyBackupFailureHintsTheSameCommand(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("backup-fail")
	h.seed(a)
	dir := t.TempDir()
	_, pubFile, _ := epKey(t, t.TempDir(), "k")
	out := filepath.Join(dir, "x.join")
	mustWrite(t, out, []byte("an older file\n"))
	prev := enrollReissue
	t.Cleanup(func() {
		enrollReissue = prev
		os.Chmod(dir, 0o700)
	})
	enrollReissue = func(ctx context.Context, d enroll.Deps, addr sap.Address, key string) (enroll.Result, error) {
		res, err := prev(ctx, d, addr, key)
		if cerr := os.Chmod(dir, 0o500); cerr != nil {
			t.Error(cerr)
		}
		return res, err
	}
	_, se, code := h.run("endpoint", "reissue", a.String(), "--public-key", pubFile, "--out", out)
	got := flat(se)
	if code != 1 || !strings.Contains(got, "was not written") || strings.Contains(got, "another --out") || !strings.Contains(got, "hint: mashctl") {
		t.Fatalf("%d %q", code, se)
	}
	if gone(t, out+".pending") {
		t.Error("the rotation marker is gone")
	}
}

// --out may name the creds path of the address, by any name of its folder: that lock file is taken once.
func TestEndpointReissueOutAtTheCredsPathTakesOneLock(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	shortLockWait(t, 20*time.Millisecond)
	a := ad("one-lock")
	h.seed(a)
	if err := epPrepDir(filepath.Dir(h.creds(a))); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	mustLink(t, filepath.Dir(h.creds(a)), alias)
	for _, out := range []string{h.creds(a), filepath.Join(alias, filepath.Base(h.creds(a)))} {
		if so, se, code := h.run("endpoint", "reissue", a.String(), "--out", out); code != 0 {
			t.Errorf("%s: %d %q %q", out, code, so, se)
		}
	}
}

// A second create at the same --out, while the first has staged its key, is refused: it cannot adopt that seed, so the
// first run's refusals and cleanup cannot remove a seed another endpoint lives on (#3059).
func TestEndpointConcurrentCreateDoesNotAdoptTheStagedSeed(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	shortLockWait(t, 20*time.Millisecond)
	p := filepath.Join(t.TempDir(), "c.join")
	var so2, se2 string
	code2 := 0
	epAfterStage = func() {
		epAfterStage = nil
		// Stopped after the directory moved: its seed would be only in <out>.pending.
		epAfterEnroll = func() { panic("killed") }
		defer func() {
			epAfterEnroll = nil
			if recover() != nil {
				code2 = -1
			}
		}()
		so2, se2, code2 = h.run("endpoint", "create", ad("second").String(), "--out", p)
	}
	t.Cleanup(func() { epAfterStage, epAfterEnroll = nil, nil })
	so, se, code := h.run("endpoint", "create", ad("first").String(), "--out", p)
	if code2 != 1 || !strings.Contains(flat(se2), "holds the lock") {
		t.Errorf("second: %d %q %q", code2, so2, se2)
	}
	if code != 0 {
		t.Fatalf("first: %d %q %q", code, so, se)
	}
	if _, ok := h.record(ad("second")); ok {
		t.Error("the second endpoint was recorded")
	}
	if have, _, err := epOutUser(p, ad("first"), true); err != nil || have != userOf(t, h, ad("first")) {
		t.Errorf("the output: %q %v", have, err)
	}
}

// A rotation that saw a marker at <out>.pending removes it only while it is still a marker: a seed put there since
// stays. Another command cannot put one there, since it is refused at the lock.
func TestEndpointSeedReplacesTheMarkerBeforeItIsRemoved(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	shortLockWait(t, 20*time.Millisecond)
	a := ad("old-marker")
	h.seed(a)
	dir := t.TempDir()
	pub, pubFile, _ := epKey(t, dir, "k")
	p := filepath.Join(dir, "m.join")
	mustWrite(t, p+".pending", epMarker(pub, a, false))
	var other string
	epBeforeMarkerWrite = func() {
		_, se, _ := h.run("endpoint", "create", ad("marker-other").String(), "--out", p)
		other = flat(se)
		mustWrite(t, p+".pending", []byte(aSeed)) // by something that takes no lock
	}
	t.Cleanup(func() { epBeforeMarkerWrite = nil })
	rec, _ := h.record(a)
	so, se, code := h.run("endpoint", "reissue", a.String(), "--public-key", pubFile, "--out", p)
	if !strings.Contains(other, "holds the lock") {
		t.Errorf("the other command: %q", other)
	}
	if code != 1 || so != "" || !strings.Contains(flat(se), "not a rotation marker") {
		t.Errorf("%d %q %q", code, so, se)
	}
	if got, err := os.ReadFile(p + ".pending"); err != nil || string(got) != aSeed {
		t.Errorf("the seed was removed or changed: %v", err)
	}
	if now, _ := h.record(a); now.User != rec.User || len(*calls) != 0 || !gone(t, p) {
		t.Error("something changed")
	}
}

// A superseded reissue removes its output only while that holds this run's key.
func TestEndpointReissueSupersededKeepsANewerOutput(t *testing.T) {
	for _, mode := range []string{"public-key", "installed-here", "out"} {
		t.Run(mode, func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			a := ad("sup-newer")
			h.seed(a)
			dir := t.TempDir()
			target := filepath.Join(dir, "new.join")
			args := []string{"endpoint", "reissue", a.String()}
			switch mode {
			case "installed-here":
				target = h.creds(a)
			case "out":
				args = append(args, "--out", target)
			default:
				_, pubFile, _ := epKey(t, dir, "k")
				args = append(args, "--out", target, "--public-key", pubFile)
			}
			const newer = "a newer file\n"
			epBeforeVerify = func() {
				rec, _ := h.record(a)
				_, other := h.e.Mint(t, ad("sup-newer2"))
				if _, err := h.adminOf().SetUser(context.Background(), a, h.e.Account, rec.User, other); err != nil {
					t.Error(err)
				}
				mustWrite(t, target, []byte(newer))
			}
			t.Cleanup(func() { epBeforeVerify = nil })
			_, se, code := h.run(args...)
			if code != 1 || !strings.Contains(flat(se), "another reissue changed") || !strings.Contains(flat(se), "was left as it is") {
				t.Fatalf("%d %q", code, se)
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != newer {
				t.Errorf("the newer output was removed or changed: %v", err)
			}
		})
	}
}

// An output that was found written is read again before it is left as it is: one that changed since is backed up and
// the new credential is written.
func TestEndpointWrittenOutputIsReadAgain(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
	const other = "another writer's file\n"
	prevCreate, prevReissue := enrollCreate, enrollReissue
	t.Cleanup(func() { enrollCreate, enrollReissue = prevCreate, prevReissue })
	check := func(t *testing.T, a sap.Address, out, pub string, join bool, args []string) {
		t.Helper()
		so, se, code := h.run(args...)
		baks := bakFiles(t, out)
		if code != 0 || len(baks) != 1 || string(mustRead(t, baks[0])) != other {
			t.Fatalf("%d %q %q %v", code, so, se, baks)
		}
		if got, _, err := epOutUser(out, a, join); err != nil || got != pub || !gone(t, out+".pending") {
			t.Errorf("the output holds %q, want %q (%v)", got, pub, err)
		}
	}
	t.Run("create", func(t *testing.T) {
		// The creds file holds the staged key and there is no record: a create stopped before the directory had it.
		a := ad("written-create")
		out := h.creds(a)
		if err := epPrepDir(filepath.Dir(out)); err != nil {
			t.Fatal(err)
		}
		pub, seed, _, err := epStageKey(out + ".pending")
		if err != nil {
			t.Fatal(err)
		}
		kp, _, err := h.keys().Account()
		if err != nil {
			t.Fatal(err)
		}
		uc := jwt.NewUserClaims(pub)
		uc.Name = a.String()
		tok, err := uc.Encode(kp)
		if err != nil {
			t.Fatal(err)
		}
		creds, err := jwt.FormatUserConfig(tok, seed)
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, out, creds)
		enrollCreate = func(ctx context.Context, d enroll.Deps, r enroll.Request) (enroll.Result, error) {
			mustWrite(t, out, []byte(other))
			return prevCreate(ctx, d, r)
		}
		check(t, a, out, pub, false, []string{"endpoint", "create", a.String()})
	})
	t.Run("reissue", func(t *testing.T) {
		a := ad("written-reissue")
		args, out := stoppedRun(t, h, "reissue", a, true)
		pub := userOf(t, h, a)
		enrollReissue = func(ctx context.Context, d enroll.Deps, addr sap.Address, key string) (enroll.Result, error) {
			mustWrite(t, out, []byte(other))
			return prevReissue(ctx, d, addr, key)
		}
		check(t, a, out, pub, true, args)
	})
}

// Two reissues with one public key both pass the first look: the second asks again under the lock and is refused.
func TestEndpointSecondReissueOfOnePublicKeyIsRefused(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	a := ad("twice")
	h.seed(a)
	dir := t.TempDir()
	_, pubFile, _ := epKey(t, dir, "k")
	p1, p2 := filepath.Join(dir, "1.join"), filepath.Join(dir, "2.join")
	first := -2
	epBeforeReissueLock = func() {
		epBeforeReissueLock = nil
		_, _, first = h.run("endpoint", "reissue", a.String(), "--public-key", pubFile, "--out", p1)
	}
	t.Cleanup(func() { epBeforeReissueLock = nil })
	so, se, code := h.run("endpoint", "reissue", a.String(), "--public-key", pubFile, "--out", p2)
	if first != 0 || code != 1 || so != "" || !strings.Contains(flat(se), "already this endpoint's key") {
		t.Errorf("%d: %d %q %q", first, code, so, se)
	}
	if !gone(t, p2) || len(*calls) != 1 {
		t.Errorf("the second run changed something: %d revocations", len(*calls))
	}
}
