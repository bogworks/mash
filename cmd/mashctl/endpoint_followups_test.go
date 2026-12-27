package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// A supplied key that the run which held the lock cancelled is not signed by the run that waited for it.
func TestEndpointReissueReadsRevocationAgainUnderTheLock(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	revoked := false
	a := ad("late-revoke")
	h.seed(a)
	pub, file, _ := epKey(t, t.TempDir(), "given")
	fakeKeyRevoked(t, func(p string) (bool, error) { return revoked && p == pub, nil })
	epBeforeReissueLock = func() { revoked = true }
	t.Cleanup(func() { epBeforeReissueLock = nil })
	out := filepath.Join(t.TempDir(), "r.join")
	before := userOf(t, h, a)
	so, se, code := h.run("endpoint", "reissue", a.String(), "--out", out, "--public-key", file)
	if code != 1 || so != "" || !strings.Contains(flat(se), "was revoked") {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if !gone(t, out) || !gone(t, out+".pending") || userOf(t, h, a) != before || len(*calls) != 0 {
		t.Error("the refused run changed something")
	}
}

// A reissue that meets the marker of a key the directory already names says which reissue finishes it, as create does,
// and doing that works.
func TestEndpointReissueLeavesALiveMarkerToItsReissue(t *testing.T) {
	for _, same := range []bool{false, true} {
		t.Run(map[bool]string{false: "other-address", true: "same-address"}[same], func(t *testing.T) {
			h, _, _ := keptEnv(t)
			a, b := ad("live-a"), ad("live-b")
			if same {
				b = a
			}
			h.seed(a)
			if !same {
				h.seed(b)
			}
			dir := t.TempDir()
			out := filepath.Join(dir, "m.join")
			livePub, live, _ := epKey(t, dir, "live")
			_, next, _ := epKey(t, dir, "next")
			if code := killAt(h, &epAfterEnroll, "endpoint", "reissue", b.String(), "--out", out, "--public-key", live); code != -1 {
				t.Fatalf("not stopped: %d", code)
			}
			_, se, code := h.run("endpoint", "reissue", a.String(), "--out", out, "--public-key", next)
			want := "mashctl endpoint reissue " + b.String() + " --out " + out + " --public-key PATH"
			if code != 1 || !strings.Contains(squeezed(se), "thatreissuefinishesit") || hintLine(t, se) != want {
				t.Fatalf("%d %q, want hint %q", code, se, want)
			}
			_, se, code = followHint(t, h, strings.Replace(want, "--public-key PATH", "--public-key "+live, 1))
			finished(t, h, b, out, livePub, se, code)
		})
	}
}

// A create or reissue whose output, read back, does not hold the run's key is no success: it keeps <out>.pending and
// names the output, and the hint leads to an end: the same command, or reissue when a create that made its own key finds
// its .pending file gone, since it recorded the endpoint and only that file held the seed.
func TestEndpointUnverifiedOutputIsNotASuccess(t *testing.T) {
	for _, c := range []string{"create", "create-rerun", "create-public-key", "create-lost", "create-lost-join", "create-rerun-lost", "reissue"} {
		t.Run(c, func(t *testing.T) {
			h, _, _ := keptEnv(t)
			a := ad("unverified")
			verb, done := "create", "created"
			args, out := []string{"endpoint", "create", a.String()}, h.creds(a)
			spoil := func() { mustWrite(t, out, []byte("not creds\n")) }
			switch c {
			case "create":
				epSyncDir = func(string) error { spoil(); return nil }
			case "create-public-key": // no .pending file: the output is read back all the same
				out = filepath.Join(t.TempDir(), "p.join")
				_, file, _ := epKey(t, t.TempDir(), "p")
				args = append(args, "--out", out, "--public-key", file)
				epAfterWrite = spoil
			case "create-rerun":
				args, out = stoppedRun(t, h, "create", a, false)
				epBeforeKeepCheck = spoil
			case "create-lost": // something else removed the .pending file
				epAfterWrite = func() { spoil(); mustMove(t, out+".pending", out+".gone") }
			case "create-lost-join":
				out = filepath.Join(t.TempDir(), "l.join")
				args = append(args, "--out", out)
				epAfterWrite = func() { spoil(); mustMove(t, out+".pending", out+".gone") }
			case "create-rerun-lost":
				args, out = stoppedRun(t, h, "create", a, false)
				epBeforeKeepCheck = func() { spoil(); mustMove(t, out+".pending", out+".gone") }
			case "reissue":
				verb, done, args[1] = "reissue", "reissued", "reissue"
				h.seed(a)
				epBeforeVerify = spoil
			}
			t.Cleanup(func() { epSyncDir, epBeforeKeepCheck, epBeforeVerify, epAfterWrite = syncDir, nil, nil, nil })
			so, se, code := h.run(args...)
			want := "endpoint " + a.String() + " was " + done + ", but " + out + ", read back, does not hold its key, so " +
				out + ".pending was kept"
			wantHint := "mashctl endpoint " + verb + " " + a.String()
			if strings.Contains(c, "lost") {
				wantHint = "mashctl endpoint reissue " + a.String()
				if c == "create-lost-join" {
					wantHint += " --out " + out
				}
			}
			lost := c == "create-public-key" || strings.Contains(c, "lost") // no .pending file
			if lost {
				want, _, _ = strings.Cut(want, ", so ")
				if c == "create-public-key" {
					wantHint = "mashctl " + strings.Join(args, " ")
				}
				if strings.Contains(se, ".pending") {
					t.Fatalf("a file that is not there is named: %q", se)
				}
			}
			if code != 1 || so != "" || !strings.Contains(squeezed(se), squeezed(want)) {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if hint := hintLine(t, se); hint != wantHint {
				t.Fatalf("hint %q", hint)
			}
			if _, err := os.Lstat(out + ".pending"); err != nil && !lost {
				t.Fatal("the pending file is gone")
			}
			epSyncDir, epBeforeKeepCheck, epBeforeVerify, epAfterWrite = syncDir, nil, nil, nil
			// The junk at the output path is in the way: each hint is followed until a run succeeds.
			for range 3 {
				_, se, code = followHint(t, h, hintLine(t, se))
				if code == 0 {
					break
				}
			}
			if code != 0 || !gone(t, out+".pending") {
				t.Fatalf("after the hints: %d %q", code, se)
			}
			if user := userOf(t, h, a); !epOutHolds(out, a, out != h.creds(a), user) {
				t.Fatalf("%s does not hold the directory's key %s", out, user)
			}
		})
	}
}

// A .pending file that cannot be looked at is not taken for a gone one: the failure says so, and the hint is the same
// command, which leads to an end once the folder can be read.
func TestEndpointPendingFileThatCannotBeLookedAtIsNotGone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root looks into any folder")
	}
	for _, c := range []string{"create", "reissue", "reissue-public-key"} {
		t.Run(c, func(t *testing.T) {
			h, _, _ := keptEnv(t)
			a := ad("nolook")
			dir := filepath.Join(t.TempDir(), "o")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(dir, "n.join")
			verb, supplied, _ := strings.Cut(c, "-")
			args := []string{"endpoint", verb, a.String(), "--out", out}
			if supplied != "" {
				_, file, _ := epKey(t, t.TempDir(), "p")
				args = append(args, "--public-key", file)
			}
			chmod := func(mode os.FileMode) {
				if err := os.Chmod(dir, mode); err != nil {
					t.Error(err)
				}
			}
			spoil := func() {
				mustWrite(t, out, []byte("not creds\n"))
				chmod(0o600) // no search permission: Lstat of a file in it fails, and not with "does not exist"
			}
			if verb == "create" {
				epAfterWrite = spoil
			} else {
				h.seed(a)
				epBeforeVerify = spoil
			}
			t.Cleanup(func() { epBeforeVerify, epAfterWrite = nil, nil; chmod(0o700) })
			so, se, code := h.run(args...)
			epBeforeVerify, epAfterWrite = nil, nil
			chmod(0o700)
			want := "endpoint " + a.String() + " was " + strings.TrimSuffix(verb, "e") + "ed, but " + out + ", read back, does not hold its key, and " +
				out + ".pending cannot be looked at: permission denied"
			if code != 1 || so != "" || !strings.Contains(squeezed(se), squeezed(want)) {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if hint := hintLine(t, se); hint != "mashctl "+strings.Join(args, " ") {
				t.Fatalf("hint %q", hint)
			}
			for range 3 {
				_, se, code = followHint(t, h, hintLine(t, se))
				if code == 0 {
					break
				}
			}
			if code != 0 || !gone(t, out+".pending") || !epOutHolds(out, a, true, userOf(t, h, a)) {
				t.Fatalf("after the hints: %d %q", code, se)
			}
		})
	}
}

// A plain reissue stopped between the directory update and the creds write leaves the previous key in the creds file.
// When its staged key is then moved aside, the hints lead to an end.
func TestEndpointStoppedReissueWithItsStagedKeyMovedAsideEnds(t *testing.T) {
	h, _, _ := keptEnv(t)
	a := ad("half")
	h.seed(a)
	args := []string{"endpoint", "reissue", a.String()}
	if code := killAt(h, &epAfterEnroll, args...); code != -1 {
		t.Fatalf("not stopped: %d", code)
	}
	staged := userOf(t, h, a)
	fakeKeyRevoked(t, func(pub string) (bool, error) { return pub == staged, nil })
	_, se, code := h.run(args...)
	for range 3 {
		if code == 0 {
			break
		}
		_, se, code = followHint(t, h, hintLine(t, se))
	}
	if code != 0 || !gone(t, h.creds(a)+".pending") || userOf(t, h, a) == staged {
		t.Fatalf("after the hints: %d %q", code, se)
	}
}

// The same stop with no room left in the staged key's record: the one hint moves the creds file of the previous key
// aside too, so the command it runs is not refused for that file.
func TestEndpointStoppedReissueWithNoRoomMovesTheCredsAsideToo(t *testing.T) {
	h, _, _ := keptEnv(t)
	a := ad("halffull")
	h.seed(a)
	args := []string{"endpoint", "reissue", a.String()}
	if code := killAt(h, &epAfterEnroll, args...); code != -1 {
		t.Fatalf("not stopped: %d", code)
	}
	staged := userOf(t, h, a)
	for h.issuedHistory0(staged) < store.IssuedMinHistory-1 {
		h.recordAt(a, staged, time.Now().Add(-time.Hour))
	}
	h.unmarkIssuedStream()
	_, se, code := h.run(args...)
	if code != 1 || !strings.Contains(squeezed(se), squeezed("move that file and "+h.creds(a)+" aside")) {
		t.Fatalf("%d %q", code, se)
	}
	if _, se, code = followHint(t, h, hintLine(t, se)); code != 0 || !gone(t, h.creds(a)+".pending") || userOf(t, h, a) == staged {
		t.Fatalf("after the hint: %d %q", code, se)
	}
}

// A reissue --out that changed the key and cannot back up the file at the output path does not say to remove it: the
// same command runs again, and the hints it leads to keep the file.
func TestEndpointReissueThatCannotBackUpSaysNoRemove(t *testing.T) {
	h, _, _ := keptEnv(t)
	a := ad("nobak")
	h.seed(a)
	dir := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "n.join")
	mustWrite(t, out, []byte("keep me\n"))
	prev := enrollReissue
	t.Cleanup(func() { enrollReissue = prev; os.Chmod(dir, 0o700) })
	enrollReissue = func(ctx context.Context, d enroll.Deps, a sap.Address, pub string) (enroll.Result, error) {
		res, err := prev(ctx, d, a, pub)
		if cerr := os.Chmod(dir, 0o500); cerr != nil {
			t.Fatal(cerr)
		}
		return res, err
	}
	args := []string{"endpoint", "reissue", a.String(), "--out", out}
	_, se, code := h.run(args...)
	if code != 1 || hintLine(t, se) != "mashctl "+strings.Join(args, " ") {
		t.Fatalf("%d %q", code, se)
	}
	enrollReissue = prev
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		_, se, code = followHint(t, h, hintLine(t, se))
		if code == 0 {
			break
		}
	}
	if code != 0 || !gone(t, out+".pending") || string(mustRead(t, out+".old")) != "keep me\n" {
		t.Fatalf("after the hints: %d %q", code, se)
	}
}

// A create --public-key that finishes a stopped rotation to the same key removes its marker, so the next rotation at
// that path is not stopped by it.
func TestEndpointCreatePublicKeyRemovesTheMarkerItFinishes(t *testing.T) {
	h, _, _ := keptEnv(t)
	a := ad("finish-marker")
	h.seed(a)
	dir := t.TempDir()
	out := filepath.Join(dir, "f.join")
	_, file, _ := epKey(t, dir, "one")
	_, next, _ := epKey(t, dir, "two")
	if code := killAt(h, &epAfterEnroll, "endpoint", "reissue", a.String(), "--out", out, "--public-key", file); code != -1 {
		t.Fatalf("not stopped: %d", code)
	}
	if _, se, code := h.run("endpoint", "create", a.String(), "--out", out, "--public-key", file); code != 0 || !gone(t, out+".pending") {
		t.Fatalf("%d %q, marker gone %v", code, se, gone(t, out+".pending"))
	}
	if _, se, code := h.run("endpoint", "reissue", a.String(), "--out", out, "--public-key", next); code != 0 {
		t.Fatalf("the next rotation: %d %q", code, se)
	}
}

// A create or reissue that makes its own key and meets the marker of a stopped rotation, or a file it cannot use as a
// staged key, keeps it and says what finishes or clears it, and doing that works.
func TestEndpointMakeKeyBesideAMarkerOrAnUnusableFileHasAHint(t *testing.T) {
	for _, verb := range []string{"create", "reissue"} {
		for _, what := range []string{"live-marker", "dead-marker", "no-seed", "open-seed"} {
			t.Run(verb+"-"+what, func(t *testing.T) {
				h, _, seed := keptEnv(t)
				a, b := ad("mm-"+verb), ad("mm-other")
				if verb == "reissue" {
					h.seed(a)
				}
				dir := t.TempDir()
				out := filepath.Join(dir, "m.join")
				pending := out + ".pending"
				args := []string{"endpoint", verb, a.String(), "--out", out}
				again := "mashctl " + strings.Join(args, " ")
				hint := "mv -n " + pending + " " + pending + ".old && " + again
				livePub, live, _ := epKey(t, dir, "live")
				switch what {
				case "live-marker":
					h.seed(b)
					if code := killAt(h, &epAfterEnroll, "endpoint", "reissue", b.String(), "--out", out, "--public-key", live); code != -1 {
						t.Fatalf("not stopped: %d", code)
					}
					hint = "mashctl endpoint reissue " + b.String() + " --out " + out + " --public-key PATH"
				case "dead-marker":
					mustWrite(t, pending, epMarker(livePub, b, false))
				case "no-seed":
					mustWrite(t, pending, []byte("not a seed"))
				case "open-seed":
					mustWrite(t, pending, seed)
					if err := os.Chmod(pending, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				was := mustRead(t, pending)
				_, se, code := h.run(args...)
				if code != 1 || hintLine(t, se) != hint || string(mustRead(t, pending)) != string(was) {
					t.Fatalf("%d %q, want hint %q", code, se, hint)
				}
				if what == "live-marker" {
					_, se, code = followHint(t, h, strings.Replace(hint, "--public-key PATH", "--public-key "+live, 1))
					finished(t, h, b, out, livePub, se, code)
					return
				}
				_, se, code = followHint(t, h, hint)
				if code != 0 || !gone(t, pending) || string(mustRead(t, pending+".old")) != string(was) {
					t.Fatalf("after the hint: %d %q", code, se)
				}
			})
		}
	}
}

// No hint after a staged key names a create of an endpoint that exists: that create could only fail.
func TestEndpointHintOfAStagedKeyNamesNoCreateOfAnEndpointThatExists(t *testing.T) {
	for _, what := range []string{"revoked", "unusable"} {
		t.Run(what, func(t *testing.T) {
			h, staged, seed := keptEnv(t)
			a := ad("exists-" + what)
			h.seed(a)
			out := filepath.Join(t.TempDir(), "e.join")
			content := []byte("not a seed")
			if what == "revoked" {
				content = seed
				fakeKeyRevoked(t, func(pub string) (bool, error) { return pub == staged, nil })
			}
			mustWrite(t, out+".pending", content)
			_, se, code := h.run("endpoint", "create", a.String(), "--out", out)
			hint := "mv -n " + out + ".pending " + out + ".pending.old && mashctl endpoint reissue " + a.String() + " --out " + out
			if code != 1 || hintLine(t, se) != hint {
				t.Fatalf("%d %q, want hint %q", code, se, hint)
			}
			_, se, code = followHint(t, h, hint)
			if code != 0 || !gone(t, out+".pending") || userOf(t, h, a) == staged {
				t.Fatalf("after the hint: %d %q", code, se)
			}
		})
	}
}

// A folder that cannot be synced after the output was written fails create and reissue, and keeps the staged key.
func TestEndpointFailedSyncKeepsTheStagedKey(t *testing.T) {
	for _, verb := range []string{"create", "reissue"} {
		t.Run(verb, func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
			a := ad("nosync")
			if verb == "reissue" {
				h.seed(a)
			}
			args, out := []string{"endpoint", verb, a.String()}, h.creds(a)
			epSyncDir = func(string) error { return os.ErrInvalid }
			t.Cleanup(func() { epSyncDir = syncDir })
			_, se, code := h.run(args...)
			if code != 1 || !strings.Contains(squeezed(se), "couldnotbesynced") || gone(t, out+".pending") {
				t.Fatalf("%d %q", code, se)
			}
		})
	}
}

// The hint for the refused key of this path's marker moves the marker aside: a run with another key that met it would
// be sent back to the refused one.
func TestEndpointRefusedMarkedKeyHintMovesTheMarker(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("marked")
	h.seed(a)
	out := filepath.Join(t.TempDir(), "m.join")
	pub, file, _ := epKey(t, t.TempDir(), "k")
	args := []string{"endpoint", "reissue", a.String(), "--out", out, "--public-key", file}
	fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
	if _, se, code := h.run(args...); code != 0 {
		t.Fatalf("%d %q", code, se)
	}
	mustWrite(t, out+".pending", epMarker(pub, a, false))
	mustMove(t, out, filepath.Join(t.TempDir(), "gone.join"))
	fakeKeyRevoked(t, func(p string) (bool, error) { return p == pub, nil })
	_, se, code := h.run(args...)
	hint := "mv -n " + out + ".pending " + out + ".pending.old && mash key create --out NAME.seed"
	if code != 1 || hintLine(t, se) != hint {
		t.Fatalf("%d %q, want hint %q", code, se, hint)
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if _, se, code := followHint(t, h, hintLine(t, se)); code != 0 {
		t.Fatalf("the hint: %d %q", code, se)
	}
	args[len(args)-1] = filepath.Join(dir, "NAME.seed.pub")
	if _, se, code := h.run(args...); code != 0 || !gone(t, out+".pending") || gone(t, out) {
		t.Fatalf("after the hint: %d %q", code, se)
	}
}

// An endpoint deleted while a reissue waits for the lock is a missing endpoint, not a server failure, in every key mode.
func TestEndpointReissueOfAnEndpointDeletedWhileItWaits(t *testing.T) {
	for _, mode := range []string{"made-key", "public-key", "resume"} {
		t.Run(mode, func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			deleted := false
			a := ad("late-delete")
			h.seed(a)
			dir := t.TempDir()
			out := filepath.Join(dir, "d.join")
			pub, file, _ := epKey(t, dir, "given")
			// a delete cancels the endpoint's key
			fakeKeyRevoked(t, func(p string) (bool, error) { return deleted && mode == "resume" && p == pub, nil })
			args := []string{"endpoint", "reissue", a.String(), "--out", out}
			if mode != "made-key" {
				args = append(args, "--public-key", file)
			}
			if mode == "resume" {
				if code := killAt(h, &epAfterEnroll, args...); code != -1 {
					t.Fatalf("not stopped: %d", code)
				}
			}
			epBeforeReissueLock = func() {
				epBeforeReissueLock = nil
				if _, se, code := h.run("endpoint", "delete", a.String(), "--yes"); code != 0 {
					t.Fatalf("delete: %d %q", code, se)
				}
				deleted = true
			}
			t.Cleanup(func() { epBeforeReissueLock = nil })
			_, se, code := h.run(args...)
			if code != 1 || !deleted || !strings.Contains(squeezed(se), squeezed("no endpoint "+a.String())) ||
				hintLine(t, se) != "mashctl endpoint list" {
				t.Fatalf("%d %q", code, se)
			}
			if _, se, code = followHint(t, h, hintLine(t, se)); code != 0 {
				t.Fatalf("after the hint: %d %q", code, se)
			}
		})
	}
}

// The note on a kept file is one sentence in JSON, and its path stands whole on a line of its own in text, also a
// relative path with spaces that passes 80 columns, and beside another such path.
func TestEndpointKeptNoteKeepsPathsWhole(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := strings.Repeat("a folder of files ", 5)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	out := dir + "/x.join"
	pending := out + ".pending"
	mustWrite(t, pending, nil)
	note := "the .pending file was kept:"
	for name, c := range map[string]struct {
		err   error
		whole []string
	}{
		"bare":    {&epBare{lines: []string{"not applied: x: y; nothing was changed"}}, []string{pending}},
		"plain":   {cliframe.Failf("the clock is behind"), []string{pending}},
		"wrapped": {cliframe.Failf("the clock is behind").WithWrap(), []string{pending}},
		"headed":  {headlined(cliframe.Failf("%s already exists", out), out), []string{out, pending}},
	} {
		err := epNoteKept(c.err, pending)
		var so, se bytes.Buffer
		epReport(&so, &se, err, false)
		for _, p := range c.whole {
			if !strings.Contains(se.String(), "\n  "+p+"\n") {
				t.Errorf("%s: %q is not whole in %q", name, p, se.String())
			}
		}
		so.Reset()
		epReport(&so, &se, err, true)
		var got struct{ Error string }
		if jerr := json.Unmarshal(so.Bytes(), &got); jerr != nil {
			t.Fatalf("%s: %v", name, jerr)
		}
		if strings.Contains(got.Error, ":;") || name == "bare" && !strings.HasSuffix(got.Error, note+" "+pending) {
			t.Errorf("%s: %q", name, got.Error)
		}
	}
}

// The same when the last room is taken after the reissue has looked, so that the write is what refuses.
func TestEndpointLastRoomTakenAfterTheLookMovesTheCredsAsideToo(t *testing.T) {
	h, _, _ := keptEnv(t)
	a := ad("lastroom")
	h.seed(a)
	args := []string{"endpoint", "reissue", a.String()}
	if code := killAt(h, &epAfterEnroll, args...); code != -1 {
		t.Fatalf("not stopped: %d", code)
	}
	staged := userOf(t, h, a)
	for h.issuedHistory0(staged) < store.IssuedMinHistory-2 {
		h.recordAt(a, staged, time.Now().Add(-time.Hour))
	}
	h.unmarkIssuedStream()
	prev := enrollReissue
	t.Cleanup(func() { enrollReissue = prev })
	ran := false
	enrollReissue = func(ctx context.Context, d enroll.Deps, a sap.Address, pub string) (enroll.Result, error) {
		ran = true
		h.recordAt(a, staged, time.Now().Add(-time.Hour))
		return prev(ctx, d, a, pub)
	}
	_, se, code := h.run(args...)
	enrollReissue = prev
	if !ran || code != 1 || !strings.Contains(squeezed(se), squeezed("move that file and "+h.creds(a)+" aside")) {
		t.Fatalf("%d %q, seam ran %v", code, se, ran)
	}
	if _, se, code = followHint(t, h, hintLine(t, se)); code != 0 || !gone(t, h.creds(a)+".pending") || userOf(t, h, a) == staged {
		t.Fatalf("after the hint: %d %q", code, se)
	}
}
