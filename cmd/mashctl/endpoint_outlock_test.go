package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// squeezed is s with all white space taken out: a long path is printed on a line of its own.
func squeezed(s string) string { return strings.Join(strings.Fields(s), "") }

// Nothing is written into a lock file: a file of the name (Gemfile.lock beside --out Gemfile) keeps its bytes, and a
// lock file that a run makes stays empty.
func TestEndpointLockFileIsNotWritten(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	out := filepath.Join(t.TempDir(), "Gemfile")
	mustWrite(t, out+".lock", []byte("GEM\n"))
	a := ad("lf")
	h.seed(ad("lf2")) // it has a creds file, so reissue takes that lock too
	for _, args := range [][]string{
		{"endpoint", "create", a.String(), "--out", out},
		{"endpoint", "reissue", a.String(), "--out", out},
		{"endpoint", "reissue", ad("lf2").String(), "--out", out},
	} {
		if _, se, code := h.run(args...); code != 0 {
			t.Fatalf("%v: %d %q", args, code, se)
		}
		if got := string(mustRead(t, out+".lock")); got != "GEM\n" {
			t.Errorf("%v wrote into the lock file: %q", args, got)
		}
		if got, _ := os.ReadFile(h.creds(ad("lf2")) + ".lock"); len(got) != 0 {
			t.Errorf("%v wrote into the creds lock file: %q", args, got)
		}
	}
}

// While another run holds the lock of the output, create and reissue are refused with nothing changed.
func TestEndpointOutputLockBusy(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	a := ad("ob")
	h.seed(a)
	out := filepath.Join(t.TempDir(), "o.join")
	holdLock(t, out+".lock")
	shortLockWait(t, 20*time.Millisecond)
	for _, args := range [][]string{
		{"endpoint", "create", ad("ob-new").String(), "--out", out},
		{"endpoint", "reissue", a.String(), "--out", out},
	} {
		state := epSnapshot(t, h, h.dir)
		so, se, code := h.run(args...)
		if code != 1 || so != "" || squeezed(se) != squeezed("error: another run is writing this file; run this again later: "+out) {
			t.Errorf("%v: %d %q %q", args, code, so, se)
		}
		if epSnapshot(t, h, h.dir) != state || !gone(t, out) || !gone(t, out+".pending") || len(*calls) != 0 {
			t.Errorf("%v changed something", args)
		}
	}
}

// Two creates on one --out path: the second, run while the first has its key staged, is refused at the lock (#3059).
func TestEndpointSharedOutputSecondRunWaits(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	shortLockWait(t, 20*time.Millisecond)
	out := filepath.Join(t.TempDir(), "s.join")
	ran := false
	epAfterStage = func() {
		epAfterStage = nil
		ran = true
		staged := mustRead(t, out+".pending")
		_, se, code := h.run("endpoint", "create", ad("s2").String(), "--out", out)
		if code != 1 || !strings.Contains(squeezed(se), "anotherruniswriting") {
			t.Errorf("second: %d %q", code, se)
		}
		if !bytes.Equal(mustRead(t, out+".pending"), staged) {
			t.Error("the second run changed the staged key")
		}
	}
	t.Cleanup(func() { epAfterStage = nil })
	if _, se, code := h.run("endpoint", "create", ad("s1").String(), "--out", out); code != 0 || !ran || !gone(t, out+".pending") {
		t.Fatalf("first: %v %d %q", ran, code, se)
	}
}

// A refused run keeps the key it staged and names the file.
func TestEndpointRefusalKeepsTheStagedKey(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("rk-taken")
	h.seed(a)
	out := filepath.Join(t.TempDir(), "t.join")
	so, se, code := h.run("endpoint", "create", a.String(), "--out", out)
	if code != 1 || so != "" || !strings.Contains(squeezed(se), squeezed(out+".pending")) || strings.Contains(se, "rm ") {
		t.Errorf("%d %q %q", code, so, se)
	}
	if _, err := nkeys.FromSeed(mustRead(t, out+".pending")); err != nil {
		t.Errorf("the staged key was not kept: %v", err)
	}
}

// Another address's staged key stays, and nothing changes, when a create or reissue of this one finds it.
func TestEndpointStagedKeyOfAnotherAddressStays(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	b := ad("fk-b")
	h.seed(b)
	out := filepath.Join(t.TempDir(), "f.join")
	if code := killAt(h, &epAfterEnroll, "endpoint", "create", ad("fk-a").String(), "--out", out); code != -1 {
		t.Fatalf("not stopped: %d", code)
	}
	staged := mustRead(t, out+".pending")
	for _, args := range [][]string{
		{"endpoint", "create", ad("fk-c").String(), "--out", out},
		{"endpoint", "reissue", b.String(), "--out", out},
	} {
		user, issued := userOf(t, h, b), len(h.issued())
		so, se, code := h.run(args...)
		if code != 1 || so != "" || !strings.Contains(squeezed(se), squeezed(out+".pending")) {
			t.Errorf("%v: %d %q %q", args, code, so, se)
		}
		if !bytes.Equal(mustRead(t, out+".pending"), staged) || userOf(t, h, b) != user || len(h.issued()) != issued || len(*calls) != 0 {
			t.Errorf("%v changed something", args)
		}
	}
}

// A second --public-key rotation on the --out path of one that was stopped is refused and leaves the first's marker,
// which the first then finishes with (#3064). So is a rotation over a staged key.
func TestEndpointRotationKeepsAnothersMarker(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
	a, b := ad("mk-a"), ad("mk-b")
	h.seed(a)
	h.seed(b)
	dir := t.TempDir()
	out := filepath.Join(dir, "m.join")
	_, first, _ := epKey(t, dir, "first")
	_, second, _ := epKey(t, dir, "second")
	if code := killAt(h, &epAfterEnroll, "endpoint", "reissue", a.String(), "--public-key", first, "--out", out); code != -1 {
		t.Fatalf("not stopped: %d", code)
	}
	for name, pending := range map[string][]byte{"marker": mustRead(t, out+".pending"), "seed": []byte(seedOf(nkeys.CreateUser))} {
		mustWrite(t, out+".pending", pending)
		for _, args := range [][]string{
			{"endpoint", "reissue", b.String(), "--public-key", second, "--out", out},
			{"endpoint", "reissue", a.String(), "--public-key", second, "--out", out},
		} {
			user, revoked := userOf(t, h, b), len(*calls)
			so, se, code := h.run(args...)
			if code != 1 || so != "" || !strings.Contains(squeezed(se), squeezed(out+".pending")) {
				t.Errorf("%s %v: %d %q %q", name, args, code, so, se)
			}
			if !bytes.Equal(mustRead(t, out+".pending"), pending) || userOf(t, h, b) != user || len(*calls) != revoked || !gone(t, out) {
				t.Errorf("%s %v changed something", name, args)
			}
		}
	}
}

// unkept is s without the note that a .pending file was kept.
func unkept(s string) string {
	return keptNote.ReplaceAllString(s, "")
}

var keptNote = regexp.MustCompile(`(;)?\s*the\s+\.pending\s+file(\s+was\s+kept:\s+[^\s"]+|\s+[^\s"]+\s+was\s+kept)`)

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

// The .pending file goes only when it is the run's own and the output, read back, holds its key.
func TestEndpointDonePendingNeedsTheKeyInTheOutput(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("done")
	ukey, _, _ := epKey(t, t.TempDir(), "mine")
	kp, _, err := h.keys().Account()
	if err != nil {
		t.Fatal(err)
	}
	uc := jwt.NewUserClaims(ukey)
	uc.Name = a.String()
	jwtText, err := uc.Encode(kp)
	if err != nil {
		t.Fatal(err)
	}
	_, _, seed := epKey(t, t.TempDir(), "other")
	out := filepath.Join(t.TempDir(), "d.join")
	pending := out + ".pending"
	join := []byte(`{"user_jwt":"` + jwtText + `"}`)
	for _, c := range []struct {
		name         string
		out, pending []byte
		gone         bool
	}{
		{"no output", nil, epMarker(uc.Subject, a, false), false},
		{"another output", []byte("an old file\n"), epMarker(uc.Subject, a, false), false},
		{"another key's staged seed", join, seed, false},
		{"another address's marker", join, epMarker(uc.Subject, ad("done2"), false), false},
		{"held", join, epMarker(uc.Subject, a, false), true},
	} {
		if c.out != nil {
			mustWrite(t, out, c.out)
		}
		mustWrite(t, pending, c.pending)
		epDonePending(out, a, true, uc.Subject)
		if gone(t, pending) != c.gone {
			t.Errorf("%s: gone %v, want %v", c.name, !c.gone, c.gone)
		}
	}
}
