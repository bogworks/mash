package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/sap"
)

// squeezed is s with all white space taken out: a long path is printed on a line of its own.
func squeezed(s string) string { return strings.Join(strings.Fields(s), "") }

// heldOutLock is the lock of the output at out, held as another run holds it.
func heldOutLock(t *testing.T, cfgDir, out string) {
	t.Helper()
	p := epOutLockPath(config.Config{Dir: cfgDir}, out)
	if err := epPrepDir(filepath.Dir(p)); err != nil {
		t.Fatal(err)
	}
	holdLock(t, p)
}

// No lock file is made beside an output the person named, and a file of that name keeps its bytes (Gemfile.lock beside
// --out Gemfile). The lock is an empty file in the locks folder of the config directory, mode 0700.
func TestEndpointNoLockBesideTheOutput(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	dir := t.TempDir()
	out := filepath.Join(dir, "Gemfile")
	mustWrite(t, out+".lock", []byte("GEM\n"))
	other := filepath.Join(dir, "other.join")
	h.seed(ad("lf2"))
	for _, args := range [][]string{
		{"endpoint", "create", ad("lf").String(), "--out", out},
		{"endpoint", "reissue", ad("lf").String(), "--out", out},
		{"endpoint", "create", ad("lf3").String(), "--out", other},
		{"endpoint", "reissue", ad("lf2").String(), "--out", other},
	} {
		if _, se, code := h.run(args...); code != 0 {
			t.Fatalf("%v: %d %q", args, code, se)
		}
	}
	if got := string(mustRead(t, out+".lock")); got != "GEM\n" {
		t.Errorf("wrote into the file beside the output: %q", got)
	}
	if !gone(t, other+".lock") {
		t.Error("a lock file was made beside the output")
	}
	locks := filepath.Join(h.dir, "locks")
	if fi, err := os.Stat(locks); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("locks folder: %v %v", fi, err)
	}
	entries, err := os.ReadDir(locks)
	if err != nil || len(entries) != 2 {
		t.Fatalf("want one lock per output: %v %v", entries, err)
	}
	for _, e := range entries {
		if got := mustRead(t, filepath.Join(locks, e.Name())); len(got) != 0 {
			t.Errorf("wrote into the lock file: %q", got)
		}
	}
}

// Two spellings of one output path have one lock: relative, "./", a symlinked folder, ".." after a symlink, and a
// folder that is not made yet. Another file has another. With no config directory the lock is beside the output.
func TestEndpointOutputLockPathIsOnePerFile(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir()}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "real", "sub")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	mustLink(t, real, filepath.Join(dir, "alias"))
	t.Chdir(dir)
	for _, c := range []struct{ want, other string }{
		{real + "/x.join", "real/sub/x.join"},
		{real + "/x.join", "./real//sub/./x.join"},
		{real + "/x.join", filepath.Join(dir, "alias", "x.join")},
		{real + "/x.join", "alias/x.join"},
		{dir + "/real/x.join", "alias/../x.join"},
		{real + "/new/deep/x.join", "alias/new/deep/x.join"},
		{real + "/new/x.join", filepath.Join(dir, "alias") + "//new/x.join"},
	} {
		if got, want := epOutLockPath(cfg, c.other), epOutLockPath(cfg, c.want); got != want {
			t.Errorf("%s and %s have two locks", c.other, c.want)
		}
	}
	if epOutLockPath(cfg, real+"/x.join") == epOutLockPath(cfg, real+"/y.join") || epOutLockPath(cfg, real+"/x.join") == epOutLockPath(cfg, dir+"/x.join") {
		t.Error("two files have one lock")
	}
	if got := epOutLockPath(config.Config{}, "a/b.join"); got != "a/b.join.lock" {
		t.Errorf("no config directory: %s", got)
	}
	// Both locks are that one file then, and it is locked once: a second lock of it would wait for the first.
	unlock, err := epLockOutputs(config.Config{}, ad("one-lock"), filepath.Join(dir, "one.join"))
	if err != nil {
		t.Fatalf("no config directory: %v", err)
	}
	unlock()
}

// While another run holds the lock of the output, however it spelled the path, create and reissue are refused with
// nothing changed. So is a run whose --out is the creds file of another address, and a create while the creds lock of its
// address is held.
func TestEndpointOutputLockBusy(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	a := ad("ob")
	h.seed(a)
	dir := t.TempDir()
	mustLink(t, dir, filepath.Join(dir, "alias"))
	out := filepath.Join(dir, "o.join")
	heldOutLock(t, h.dir, filepath.Join(dir, "alias", "o.join"))
	heldOutLock(t, h.dir, h.creds(a))
	holdLock(t, h.creds(ad("ob-creds"))+".lock")
	shortLockWait(t, 20*time.Millisecond)
	for _, c := range []struct {
		out  string
		args []string
	}{
		{out, []string{"endpoint", "create", ad("ob-new").String(), "--out", out}},
		{out, []string{"endpoint", "reissue", a.String(), "--out", out}},
		{h.creds(a), []string{"endpoint", "create", a.String()}},
		{h.creds(a), []string{"endpoint", "create", ad("ob-new").String(), "--out", h.creds(a)}},
		{h.creds(ad("ob-creds")), []string{"endpoint", "create", ad("ob-creds").String()}},
		{filepath.Join(dir, "p.join"), []string{"endpoint", "create", ad("ob-creds").String(), "--out", filepath.Join(dir, "p.join")}},
	} {
		state := epSnapshot(t, h, dir)
		issued := len(h.issued())
		so, se, code := h.run(c.args...)
		if code != 1 || so != "" || squeezed(se) != squeezed("error: another run is writing this file; run this again later: "+c.out) &&
			squeezed(se) != squeezed("error: another run is writing "+c.out+"; run this again later") {
			t.Errorf("%v: %d %q %q", c.args, code, so, se)
		}
		if epSnapshot(t, h, dir) != state || len(h.issued()) != issued || !gone(t, out) || !gone(t, out+".pending") || len(*calls) != 0 {
			t.Errorf("%v changed something", c.args)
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

// A create --public-key, which stages no key, does not replace the output while another run that holds its lock has a
// key staged beside it.
func TestEndpointPublicCreateWaitsForTheOutput(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	shortLockWait(t, 20*time.Millisecond)
	dir := t.TempDir()
	out := filepath.Join(dir, "s.join")
	mustWrite(t, out, []byte("an old file\n"))
	_, pubFile, _ := epKey(t, dir, "k")
	ran := false
	epAfterStage = func() {
		epAfterStage = nil
		ran = true
		staged := mustRead(t, out+".pending")
		_, se, code := h.run("endpoint", "create", ad("pw2").String(), "--out", out, "--public-key", pubFile)
		if code != 1 || !strings.Contains(squeezed(se), "anotherruniswriting") {
			t.Errorf("second: %d %q", code, se)
		}
		if !bytes.Equal(mustRead(t, out+".pending"), staged) || string(mustRead(t, out)) != "an old file\n" || len(bakFiles(t, out)) != 0 {
			t.Error("the second run changed a file")
		}
	}
	t.Cleanup(func() { epAfterStage = nil })
	if _, se, code := h.run("endpoint", "create", ad("pw1").String(), "--out", out); code != 0 || !ran {
		t.Fatalf("first: %v %d %q", ran, code, se)
	}
}

// The other order: while a create --public-key runs, after it looked for <out>.pending, no run stages a key there, so
// there is none to keep the output for (#3059).
func TestEndpointNoKeyIsStagedDuringAPublicCreate(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	shortLockWait(t, 20*time.Millisecond)
	dir := t.TempDir()
	out := filepath.Join(dir, "s.join")
	mustWrite(t, out, []byte("an old file\n"))
	_, pubFile, _ := epKey(t, dir, "k")
	ran := false
	prev := enrollCreate
	enrollCreate = func(ctx context.Context, d enroll.Deps, r enroll.Request) (enroll.Result, error) {
		enrollCreate = prev
		ran = true
		_, se, code := h.run("endpoint", "create", ad("po2").String(), "--out", out)
		if code != 1 || !strings.Contains(squeezed(se), "anotherruniswriting") || !gone(t, out+".pending") {
			t.Errorf("second: %d %q", code, se)
		}
		return prev(ctx, d, r)
	}
	t.Cleanup(func() { enrollCreate = prev })
	if _, se, code := h.run("endpoint", "create", ad("po1").String(), "--out", out, "--public-key", pubFile); code != 0 || !ran {
		t.Fatalf("first: %v %d %q", ran, code, se)
	}
	if baks := bakFiles(t, out); len(baks) != 1 || string(mustRead(t, baks[0])) != "an old file\n" {
		t.Errorf("the old file was not backed up: %v", baks)
	}
}

// A run that is refused and leaves nothing to finish removes the .pending file it made. It keeps it after an
// unclear failure, and a run keeps the file an earlier run left, refused or not.
func TestEndpointRefusedRunRemovesOnlyWhatItMade(t *testing.T) {
	refusal := &enroll.Refusal{Code: enroll.CodeKeyRetired, Msg: "retired"}
	behind := &enroll.Refusal{Code: enroll.CodeClockBehind, Msg: "behind"}
	unclear := errors.New("connection lost")
	prevCreate, prevReissue := enrollCreate, enrollReissue
	t.Cleanup(func() { enrollCreate, enrollReissue = prevCreate, prevReissue })
	n := 0
	for _, c := range []struct {
		verb, mode string
		err        error
		removed    bool
	}{
		{"create", "seed", refusal, true},
		{"create", "seed", behind, false},
		{"create", "seed", unclear, false},
		{"reissue", "seed", refusal, true},
		{"reissue", "seed", &epFutureIssuedError{errors.New("future")}, true},
		{"reissue", "seed", ctlkeys.ErrApplyRunning, true},
		{"reissue", "seed", behind, false},
		{"reissue", "seed", unclear, false},
		{"reissue", "marker", refusal, true},
		{"reissue", "marker", &epFutureIssuedError{errors.New("future")}, true},
		{"reissue", "marker", ctlkeys.ErrApplyRunning, true},
		{"reissue", "marker", behind, true},
		{"reissue", "marker", unclear, false},
	} {
		for _, earlier := range []bool{false, true} {
			n++
			// One server for each run: they are too many for one.
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
			name := fmt.Sprintf("%s %s %v earlier=%v", c.verb, c.mode, c.err, earlier)
			a := ad(fmt.Sprintf("made-%d", n))
			if c.verb == "reissue" {
				h.seed(a)
			}
			dir := t.TempDir()
			out := filepath.Join(dir, "m.join")
			args := []string{"endpoint", c.verb, a.String(), "--out", out}
			if c.mode == "marker" {
				_, pub, _ := epKey(t, dir, "k")
				args = append(args, "--public-key", pub)
			}
			enrollCreate, enrollReissue = prevCreate, prevReissue
			if earlier {
				hook := &epAfterStage
				if c.mode == "marker" {
					hook = &epBeforeRevokeCheck
				}
				if code := killAt(h, hook, args...); code != -1 {
					t.Fatalf("%s: not stopped: %d", name, code)
				}
				mustRead(t, out+".pending")
			}
			enrollCreate = func(context.Context, enroll.Deps, enroll.Request) (enroll.Result, error) {
				return enroll.Result{}, c.err
			}
			enrollReissue = func(context.Context, enroll.Deps, sap.Address, string) (enroll.Result, error) {
				return enroll.Result{}, c.err
			}
			_, se, code := h.run(args...)
			removed := c.removed && !earlier
			if code != 1 || gone(t, out+".pending") != removed {
				t.Errorf("%s: %d, removed %v, want %v: %q", name, code, !removed, removed, se)
			}
			if named := strings.Contains(squeezed(se), squeezed(out+".pending")); named == removed && c.verb == "create" {
				t.Errorf("%s: the file named %v: %q", name, named, se)
			}
		}
	}
}

// A create for a taken or a deleted address leaves no key behind, and says only why it was refused. A refused rotation
// does not block the next key at its path.
func TestEndpointRefusalLeavesNothing(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
	a, b := ad("left-a"), ad("left-b")
	h.seed(a)
	h.seed(b)
	dir := t.TempDir()
	out := filepath.Join(dir, "l.join")
	so, se, code := h.run("endpoint", "create", a.String(), "--out", out)
	if code != 1 || so != "" || flat(se) != flat("error: "+a.String()+" already exists") || !gone(t, out+".pending") {
		t.Errorf("%d %q %q", code, so, se)
	}
	var bound bytes.Buffer
	bound.WriteString(userOf(t, h, b))
	taken := filepath.Join(dir, "taken.pub")
	mustWrite(t, taken, bound.Bytes())
	if _, se, code = h.run("endpoint", "reissue", a.String(), "--public-key", taken, "--out", out); code != 1 || !gone(t, out+".pending") {
		t.Errorf("another address's key: %d %q", code, se)
	}
	_, next, _ := epKey(t, dir, "next")
	if _, se, code = h.run("endpoint", "reissue", a.String(), "--public-key", next, "--out", out); code != 0 {
		t.Errorf("the next key: %d %q", code, se)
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

// The .pending file goes only while it holds the run's key, and then when the output holds that key or the run that
// made it was refused.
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
		epRemovePending(out, a, true, uc.Subject, false)
		if gone(t, pending) != c.gone {
			t.Errorf("%s: gone %v, want %v", c.name, !c.gone, c.gone)
		}
		// A refused maker needs no output, and still only removes a file that holds its key.
		mustWrite(t, pending, c.pending)
		epRemovePending(out, a, true, uc.Subject, true)
		if own := bytes.Equal(c.pending, epMarker(uc.Subject, a, false)); gone(t, pending) != own {
			t.Errorf("%s, refused: gone %v, want %v", c.name, !own, own)
		}
	}
}
