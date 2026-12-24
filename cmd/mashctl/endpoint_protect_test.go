package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/sap"
)

// seedOf is the seed line of a new key of the kind create makes.
func seedOf(create func() (nkeys.KeyPair, error)) string {
	kp, err := create()
	if err != nil {
		panic(err)
	}
	seed, err := kp.Seed()
	if err != nil {
		panic(err)
	}
	return string(seed) + "\n"
}

// aSeed is what a seed file holds.
var aSeed = seedOf(nkeys.CreateUser)

// aPEMKey is the shape of a PEM private key file (the body is no key).
const aPEMKey = "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"

// keptPaths puts, at path, each thing an endpoint command never replaces.
var keptPaths = map[string]func(t *testing.T, path string){
	"directory": func(t *testing.T, p string) { mustMkdir(t, p) },
	"link to a directory": func(t *testing.T, p string) {
		mustMkdir(t, p+".d")
		mustLink(t, p+".d", p)
	},
	"dangling link":   func(t *testing.T, p string) { mustLink(t, p+".nothing", p) },
	"user seed":       func(t *testing.T, p string) { mustWrite(t, p, []byte(aSeed)) },
	"account seed":    func(t *testing.T, p string) { mustWrite(t, p, []byte(seedOf(nkeys.CreateAccount))) },
	"operator seed":   func(t *testing.T, p string) { mustWrite(t, p, []byte(seedOf(nkeys.CreateOperator))) },
	"curve seed":      func(t *testing.T, p string) { mustWrite(t, p, []byte(seedOf(nkeys.CreateCurveKeys))) },
	"PEM private key": func(t *testing.T, p string) { mustWrite(t, p, []byte(aPEMKey)) },
	"server key with its certificate": func(t *testing.T, p string) {
		mustWrite(t, p, []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"+strings.ReplaceAll(aPEMKey, "PRIVATE", "EC PRIVATE")))
	},
	"seed in text": func(t *testing.T, p string) {
		mustWrite(t, p, []byte("# my key\nexport SEED=\""+seedOf(nkeys.CreateUser)[:58]+"\"\n"))
	},
	"link to a seed": func(t *testing.T, p string) {
		mustWrite(t, p+".target", []byte(aSeed))
		mustLink(t, p+".target", p)
	},
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
}

func mustLink(t *testing.T, target, p string) {
	t.Helper()
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// pathState is what is at path, so that a test can tell that nothing touched it.
func pathState(t *testing.T, path string) string {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := os.Readlink(path)
	var b []byte
	if fi.Mode().IsRegular() || target != "" {
		b, _ = os.ReadFile(path)
	}
	return fi.Mode().String() + " " + target + " " + string(b)
}

// A directory and a seed file at the output path are refused, as before, before anything is written, recorded or
// rotated.
func TestEndpointNeverReplaces(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	old := ad("kept")
	h.seed(old)
	dir := t.TempDir()
	_, pubFile, _ := epKey(t, dir, "k")
	n := 0
	for kind, put := range keptPaths {
		for name, args := range map[string][]string{
			"create out":      {"endpoint", "create", ad("new").String()},
			"create public":   {"endpoint", "create", ad("new").String(), "--public-key", pubFile},
			"create dry run":  {"endpoint", "create", ad("new").String(), "--dry-run"},
			"reissue out":     {"endpoint", "reissue", old.String()},
			"reissue public":  {"endpoint", "reissue", old.String(), "--public-key", pubFile},
			"reissue dry run": {"endpoint", "reissue", old.String(), "--dry-run"},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				n++
				p := filepath.Join(dir, fmt.Sprintf("o%d", n))
				put(t, p)
				was, state, records, issued := pathState(t, p), epSnapshot(t, h, h.dir), len(h.records()), len(h.issued())
				so, se, code := h.run(append(args, "--out", p)...)
				if code != 1 || so != "" || flat(se) != flat(refusedPath(p)) {
					t.Errorf("%d %q %q", code, so, se)
				}
				if pathState(t, p) != was || epSnapshot(t, h, h.dir) != state || len(h.records()) != records || len(h.issued()) != issued {
					t.Error("a refusal changed something")
				}
				if m, _ := filepath.Glob(p + ".[bp]*"); len(m) != 0 {
					t.Errorf("left beside the path: %v", m)
				}
			})
		}
		// the creds file in the config folder
		t.Run(kind+"/create here", func(t *testing.T) {
			n++
			a := ad(fmt.Sprintf("here%d", n))
			p := h.creds(a)
			put(t, p)
			was, records, issued := pathState(t, p), len(h.records()), len(h.issued())
			so, se, code := h.run("endpoint", "create", a.String())
			if code != 1 || so != "" || flat(se) != flat(refusedPath(p)) {
				t.Errorf("%d %q %q", code, so, se)
			}
			if pathState(t, p) != was || len(h.records()) != records || len(h.issued()) != issued || !gone(t, p+".pending") {
				t.Error("a refusal changed something")
			}
		})
	}
	// reissue with no --out: the check of the current creds file refuses, as before
	p := h.creds(old)
	mustMove(t, p, p+".aside")
	for _, kind := range []string{"directory", "user seed"} {
		keptPaths[kind](t, p)
		was := pathState(t, p)
		so, se, code := h.run("endpoint", "reissue", old.String())
		if code != 1 || so != "" || pathState(t, p) != was || !gone(t, p+".pending") {
			t.Errorf("%s: %d %q %q", kind, code, so, se)
		}
		mustMove(t, p, p+"."+kind[:3])
	}
	if len(*calls) != 0 {
		t.Errorf("a key was revoked: %+v", *calls)
	}
}

// A creds file and a join file hold a seed and are replaced all the same: they are what gets backed up.
func TestEndpointReplacesCredsAndJoinFiles(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	dir := t.TempDir()
	uk, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	seed, _ := uk.Seed()
	pub, _ := uk.PublicKey()
	ak, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.NewUserClaims(pub).Encode(ak)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := jwt.FormatUserConfig(tok, seed)
	if err != nil {
		t.Fatal(err)
	}
	join, err := joinBase{servers: []string{"tls://a:4222"}}.withCreds("a.b.c", creds).Encode()
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{"creds": creds, "join": join} {
		p := filepath.Join(dir, name)
		mustWrite(t, p, content)
		_, se, code := h.run("endpoint", "create", ad("over-"+name).String(), "--out", p)
		baks := bakFiles(t, p)
		if code != 0 || len(baks) != 1 || !bytes.Equal(mustRead(t, baks[0]), content) {
			t.Errorf("%s: %d %q %v", name, code, se, baks)
		}
	}
}

// A seed file put at --out after the command first looked is not replaced either: under the lock, before the key is
// rotated, a reissue refuses; after that, the file is left and the command says so.
func TestEndpointSeedThatAppears(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	a := ad("late")
	h.seed(a)
	dir := t.TempDir()
	_, pubFile, _ := epKey(t, dir, "k")
	p := filepath.Join(dir, "early.join")
	prev := keyRevokedAt
	ran := false
	fakeKeyRevoked(t, func(string) (bool, error) {
		ran = true
		mustWrite(t, p, []byte(aSeed))
		return false, nil
	})
	issued := len(h.issued())
	so, se, code := h.run("endpoint", "reissue", a.String(), "--public-key", pubFile, "--out", p)
	keyRevokedAt = prev
	if !ran || code != 1 || so != "" || flat(se) != flat(refusedPath(p)) || len(h.issued()) != issued || len(*calls) != 0 || !gone(t, p+".pending") {
		t.Errorf("under the lock: %v %d %q %q", ran, code, so, se)
	}
	if string(mustRead(t, p)) != aSeed || len(bakFiles(t, p)) != 0 {
		t.Error("the seed file changed")
	}

	for _, verb := range []string{"create", "reissue"} {
		p := filepath.Join(dir, verb+".join")
		name := a
		if verb == "create" {
			name = ad("late2")
		}
		epAfterEnroll = func() { mustWrite(t, p, []byte(aSeed)) }
		so, se, code := h.run("endpoint", verb, name.String(), "--out", p)
		epAfterEnroll = nil
		if code != 1 || so != "" || !strings.Contains(flat(se), "appeared while the command ran") {
			t.Errorf("%s: %d %q %q", verb, code, so, se)
		}
		if string(mustRead(t, p)) != aSeed || len(bakFiles(t, p)) != 0 {
			t.Errorf("%s: the seed file changed", verb)
		}
	}
}

// refusedPath is the refusal of a path that is not replaced, as a test reads it.
func refusedPath(path string) string {
	if wide(path + " already exists") {
		return "error: the file already exists " + path + "\n"
	}
	return "error: " + path + " already exists\n"
}

// A reissue that was stopped, or is still running, leaves a creds file with the old key beside <out>.pending. A create
// that finds them writes under the creds lock, as reissue does: while another run holds it, create changes nothing.
func TestEndpointCreateOverOtherCredsTakesTheLock(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	for name, hook := range map[string]*func(){
		"directory moved":     &epAfterEnroll,
		"directory not moved": &epAfterStage,
	} {
		t.Run(name, func(t *testing.T) {
			a := ad("lk-" + map[*func()]string{&epAfterEnroll: "moved", &epAfterStage: "staged"}[hook])
			if _, se, code := h.run("endpoint", "create", a.String()); code != 0 {
				t.Fatalf("create: %d %q", code, se)
			}
			if code := killAt(h, hook, "endpoint", "reissue", a.String()); code != -1 {
				t.Fatalf("not stopped: %d", code)
			}
			out, pending := h.creds(a), h.creds(a)+".pending"
			creds, staged := mustRead(t, out), mustRead(t, pending)
			holdLock(t, out+".lock")
			prev := epLockWait
			epLockWait = 20 * time.Millisecond
			t.Cleanup(func() { epLockWait = prev })

			so, se, code := h.run("endpoint", "create", a.String())
			if code != 1 || so != "" || !bytes.Contains([]byte(flat(se)), []byte("holds the lock")) {
				t.Errorf("%d %q %q", code, so, se)
			}
			if b, err := os.ReadFile(out); err != nil || !bytes.Equal(b, creds) {
				t.Errorf("the creds file changed under another run's lock: %v", err)
			}
			if b, err := os.ReadFile(pending); err != nil || !bytes.Equal(b, staged) {
				t.Errorf("the staged key changed under another run's lock: %v", err)
			}
			if baks := bakFiles(t, out); len(baks) != 0 {
				t.Errorf("backups: %v", baks)
			}
		})
	}
}

// Endpoint A, stopped after enrolment, leaves <out>.pending beside an old join file: that is A's only copy of its live
// seed. A create of the taken address B with the same --out is refused and does not remove it.
func TestEndpointKeepsAnotherEndpointsStagedSeed(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a, b := ad("seed-a"), ad("seed-b")
	h.seed(b)
	p := filepath.Join(t.TempDir(), "shared.join")
	if code := killAt(h, &epAfterEnroll, "endpoint", "create", a.String(), "--out", p); code != -1 {
		t.Fatalf("not stopped: %d", code)
	}
	mustWrite(t, p, []byte("an old join file\n"))
	staged := mustRead(t, p+".pending")
	so, se, code := h.run("endpoint", "create", b.String(), "--out", p)
	if code != 1 || so != "" || !strings.Contains(flat(se), b.String()+" already exists") {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if got, err := os.ReadFile(p + ".pending"); err != nil || !bytes.Equal(got, staged) {
		t.Errorf("A's staged seed was removed or changed: %v", err)
	}
}

// A run stopped between the move of the old file and the write of the new one leaves the backup and <out>.pending, and
// the same command completes it.
func TestEndpointStoppedBetweenBackupAndWrite(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	dir := t.TempDir()
	again := ad("cut-reissue")
	if _, se, code := h.run("endpoint", "create", again.String(), "--out", filepath.Join(dir, "first.join")); code != 0 {
		t.Fatalf("create: %d %q", code, se)
	}
	for name, c := range map[string]struct {
		out  string
		args []string
	}{
		"create join":  {filepath.Join(dir, "c.join"), []string{"endpoint", "create", ad("cut-join").String(), "--out", filepath.Join(dir, "c.join")}},
		"create here":  {h.creds(ad("cut-here")), []string{"endpoint", "create", ad("cut-here").String()}},
		"reissue join": {filepath.Join(dir, "r.join"), []string{"endpoint", "reissue", again.String(), "--out", filepath.Join(dir, "r.join")}},
	} {
		t.Run(name, func(t *testing.T) {
			const old = "an old file\n"
			if err := os.MkdirAll(filepath.Dir(c.out), 0o700); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, c.out, []byte(old))
			if code := killAt(h, &epAfterEnroll, c.args...); code != -1 {
				t.Fatalf("not stopped: %d", code)
			}
			baks := bakFiles(t, c.out)
			if len(baks) != 1 || string(mustRead(t, baks[0])) != old || !gone(t, c.out) || gone(t, c.out+".pending") {
				t.Fatalf("after the kill: %v", baks)
			}
			so, se, code := h.run(c.args...)
			if code != 0 || gone(t, c.out) || !gone(t, c.out+".pending") {
				t.Fatalf("rerun: %d %q %q", code, so, se)
			}
			if got := bakFiles(t, c.out); len(got) != 1 || string(mustRead(t, got[0])) != old {
				t.Errorf("the backup after the rerun: %v", got)
			}
		})
	}
}

// Two runs on one output path: the second runs while the first is between its look and its write. Nothing is lost: the
// first either moves the second's file aside too, or, having found no file, leaves it and says that it appeared.
func TestEndpointTwoRunsOnOnePath(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	dir := t.TempDir()
	for _, existed := range []bool{true, false} {
		t.Run(fmt.Sprintf("file there %v", existed), func(t *testing.T) {
			sub := filepath.Join(dir, fmt.Sprintf("%v", existed))
			mustMkdir(t, sub)
			p := filepath.Join(sub, "one.join")
			const old = "an old file\n"
			if existed {
				mustWrite(t, p, []byte(old))
			}
			first, firstKey, _ := epKey(t, sub, "first")
			_, secondKey, _ := epKey(t, sub, "second")
			var second []byte
			fakeKeyRevoked(t, func(pub string) (bool, error) {
				if pub == first && second == nil {
					_, se, code := h.run("endpoint", "create", ad(fmt.Sprintf("second-%v", existed)).String(), "--public-key", secondKey, "--out", p)
					if code != 0 {
						t.Errorf("second: %d %q", code, se)
					}
					second = mustRead(t, p)
				}
				return false, nil
			})
			so, se, code := h.run("endpoint", "create", ad(fmt.Sprintf("first-%v", existed)).String(), "--public-key", firstKey, "--out", p)
			var kept []string
			for _, b := range bakFiles(t, p) {
				kept = append(kept, string(mustRead(t, b)))
			}
			if !existed {
				if code != 1 || so != "" || !strings.Contains(flat(se), "appeared while the command ran") || !bytes.Equal(mustRead(t, p), second) || len(kept) != 0 {
					t.Errorf("%d %q %q %v", code, so, se, kept)
				}
				return
			}
			slices.Sort(kept)
			want := []string{old, string(second)}
			slices.Sort(want)
			if code != 0 || bytes.Equal(mustRead(t, p), second) || !slices.Equal(kept, want) {
				t.Errorf("%d %q %q: %d backups", code, so, se, len(kept))
			}
		})
	}
}

// A write that fails after the old file was moved names the backup.
func TestEndpointFailedWriteNamesTheBackup(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	dir := t.TempDir()
	a := ad("named")
	h.seed(a)
	_, pubFile, _ := epKey(t, dir, "k")
	for name, args := range map[string][]string{
		"create":         {"endpoint", "create", ad("named2").String()},
		"reissue":        {"endpoint", "reissue", a.String()},
		"reissue public": {"endpoint", "reissue", a.String(), "--public-key", pubFile},
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".join")
			mustWrite(t, p, []byte("old\n"))
			epAfterEnroll = func() { mustWrite(t, p, []byte("newer\n")) }
			t.Cleanup(func() { epAfterEnroll = nil })
			so, se, code := h.run(append(args, "--out", p)...)
			baks := bakFiles(t, p)
			if code != 1 || so != "" || len(baks) != 1 || !strings.Contains(flat(se), "appeared while the command ran") || !strings.Contains(flat(se), flat("the old file is "+baks[0])) {
				t.Fatalf("%d %q %q %v", code, so, se, baks)
			}
			if string(mustRead(t, p)) != "newer\n" || string(mustRead(t, baks[0])) != "old\n" {
				t.Error("a file was lost")
			}
		})
	}
}

// An ordinary file put at the output path of a reissue after the command looked is left alone.
func TestEndpointReissueFileThatAppears(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	a := ad("ordinary")
	h.seed(a)
	dir := t.TempDir()
	_, pubFile, _ := epKey(t, dir, "k")
	p := filepath.Join(dir, "late.join")
	const text = "somebody's notes\n"
	ran := false
	fakeKeyRevoked(t, func(string) (bool, error) {
		ran = true
		mustWrite(t, p, []byte(text))
		return false, nil
	})
	issued := len(h.issued())
	so, se, code := h.run("endpoint", "reissue", a.String(), "--public-key", pubFile, "--out", p)
	if !ran || code != 1 || so != "" || flat(se) != flat(refusedPath(p)) || len(h.issued()) != issued || len(*calls) != 0 || !gone(t, p+".pending") {
		t.Errorf("%v %d %q %q", ran, code, so, se)
	}
	if string(mustRead(t, p)) != text || len(bakFiles(t, p)) != 0 {
		t.Error("the file was moved or changed")
	}
}

// Endpoint A, stopped after enrolment, has its live seed only in <out>.pending. Nothing a run for another address B does
// with the same --out removes or changes it, with the path free or with an old join file there.
func TestEndpointStagedSeedOfAnotherEndpointStays(t *testing.T) {
	b := ad("other-b")
	dir := t.TempDir()
	_, pubFile, _ := epKey(t, dir, "k")
	n := 0
	for name, c := range map[string]struct {
		args  []string
		says  string // part of the refusal
		names bool   // the refusal names the kept file
	}{
		"create taken":     {[]string{"endpoint", "create", b.String()}, b.String() + " already exists", true},
		"create dry run":   {[]string{"endpoint", "create", b.String(), "--dry-run"}, b.String() + " already exists", true},
		"reissue":          {[]string{"endpoint", "reissue", b.String()}, "already issued to another address", false},
		"reissue public":   {[]string{"endpoint", "reissue", b.String(), "--public-key", pubFile}, "not a rotation marker", true},
		"public, dry run":  {[]string{"endpoint", "reissue", b.String(), "--public-key", pubFile, "--dry-run"}, "not a rotation marker", true},
		"reissue, dry run": {[]string{"endpoint", "reissue", b.String(), "--dry-run"}, "already issued to another address", false},
	} {
		for _, old := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, old file %v", name, old), func(t *testing.T) {
				h := newFleetEnv(t) // one each: the test server has room for a few endpoints only
				fakeRevoke(t, nil)
				h.seed(b)
				n++
				p := filepath.Join(dir, fmt.Sprintf("s%d.join", n))
				a := ad(fmt.Sprintf("seed-a%d", n))
				if code := killAt(h, &epAfterEnroll, "endpoint", "create", a.String(), "--out", p); code != -1 {
					t.Fatalf("not stopped: %d", code)
				}
				if old {
					mustWrite(t, p, []byte("an old join file\n"))
				}
				staged := mustRead(t, p+".pending")
				so, se, code := h.run(append(c.args, "--out", p)...)
				if code != 1 || so != "" || !strings.Contains(flat(se), c.says) {
					t.Errorf("%d %q %q", code, so, se)
				}
				if c.names && (!strings.Contains(se, p+".pending") || strings.Contains(se, "rm ")) {
					t.Errorf("the kept file is not named: %q", se)
				}
				if got, err := os.ReadFile(p + ".pending"); err != nil || !bytes.Equal(got, staged) {
					t.Errorf("A's staged seed was removed or changed: %v", err)
				}
				if old && string(mustRead(t, p)) != "an old join file\n" {
					t.Error("the old join file changed")
				}
			})
		}
	}
}

// A create over a creds file in the config folder, with no staged key, writes under the creds lock: while another run
// holds it, nothing is changed.
func TestEndpointCreateOverAFileTakesTheLock(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("lk-nobody")
	out := h.creds(a)
	mustWrite(t, out, []byte("an old file\n"))
	holdLock(t, out+".lock")
	prev := epLockWait
	epLockWait = 20 * time.Millisecond
	t.Cleanup(func() { epLockWait = prev })
	records, issued := len(h.records()), len(h.issued())
	so, se, code := h.run("endpoint", "create", a.String())
	if code != 1 || so != "" || !strings.Contains(flat(se), "holds the lock") {
		t.Errorf("%d %q %q", code, so, se)
	}
	if string(mustRead(t, out)) != "an old file\n" || len(bakFiles(t, out)) != 0 || !gone(t, out+".pending") || len(h.records()) != records || len(h.issued()) != issued {
		t.Error("something changed under another run's lock")
	}
}

// A reissue that finds the staged key of an earlier run and is then refused, or overtaken by another run, did not make
// that key and did not finish with it: it stays.
func TestEndpointReissueKeepsAnEarlierStagedKey(t *testing.T) {
	for name, c := range map[string]struct {
		stop func(h *fleetEnv, a sap.Address)
		says string
	}{
		"future issued": {func(h *fleetEnv, a sap.Address) {
			rec, _ := h.record(a)
			epBeforeRevokeCheck = func() { h.recordIssuedAt(rec.User, time.Now().Add(time.Hour)) }
		}, "issued"},
		"superseded": {func(h *fleetEnv, a sap.Address) {
			epBeforeVerify = func() {
				rec, _ := h.record(a)
				_, other := h.e.Mint(h.t, ad("other"))
				if _, err := h.adminOf().SetUser(context.Background(), a, h.e.Account, rec.User, other); err != nil {
					h.t.Error(err)
				}
			}
		}, "another reissue changed"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			a := ad("earlier")
			h.seed(a)
			p := filepath.Join(t.TempDir(), "e.join")
			if code := killAt(h, &epAfterStage, "endpoint", "reissue", a.String(), "--out", p); code != -1 {
				t.Fatalf("not stopped: %d", code)
			}
			staged := mustRead(t, p+".pending")
			t.Cleanup(func() { epBeforeRevokeCheck, epBeforeVerify = nil, nil })
			c.stop(h, a)
			so, se, code := h.run("endpoint", "reissue", a.String(), "--out", p)
			if code != 1 || so != "" || !strings.Contains(flat(se), c.says) {
				t.Errorf("%d %q %q", code, so, se)
			}
			if got, err := os.ReadFile(p + ".pending"); err != nil || !bytes.Equal(got, staged) {
				t.Errorf("the staged key was removed or changed: %v", err)
			}
		})
	}
}

// A seed that appears between the check of <out>.pending and the write of the rotation marker stays as it is: the
// reissue refuses before anything changes.
func TestEndpointSeedAppearsBeforeTheMarker(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	a := ad("pre-marker")
	h.seed(a)
	dir := t.TempDir()
	_, pubFile, _ := epKey(t, dir, "k")
	p := filepath.Join(dir, "m.join")
	ran := false
	epBeforeMarkerWrite = func() {
		ran = true
		mustWrite(t, p+".pending", []byte(aSeed))
	}
	t.Cleanup(func() { epBeforeMarkerWrite = nil })
	rec, _ := h.record(a)
	issued := len(h.issued())
	so, se, code := h.run("endpoint", "reissue", a.String(), "--public-key", pubFile, "--out", p)
	if !ran || code != 1 || so != "" || !strings.Contains(flat(se), "cannot record the rotation") {
		t.Fatalf("%v %d %q %q", ran, code, so, se)
	}
	if got, err := os.ReadFile(p + ".pending"); err != nil || string(got) != aSeed {
		t.Errorf("the seed was removed or changed: %v", err)
	}
	if now, _ := h.record(a); now.User != rec.User || len(h.issued()) != issued || len(*calls) != 0 || !gone(t, p) {
		t.Error("something changed")
	}
}

// The output of a stopped run is replaced in place only while it holds that run's key: a file put there since is moved
// aside first.
func TestEndpointReplaceReadsTheOutputAgain(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	for _, verb := range []string{"create", "reissue"} {
		t.Run(verb, func(t *testing.T) {
			fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
			a := ad("again-" + verb)
			args, out := stoppedRun(t, h, verb, a, true)
			iat := outIat(t, out, a, true)
			pub := userOf(t, h, a)
			h.recordTaggedAt(a, pub, renewTag, time.Unix(iat+1, 0))
			fakeKeyRevokedAt(t, pub, time.Unix(iat, 0))
			passSecond(iat)
			const other = "another run's file\n"
			prevCreate, prevReissue := enrollCreate, enrollReissue
			t.Cleanup(func() { enrollCreate, enrollReissue = prevCreate, prevReissue })
			enrollCreate = func(ctx context.Context, d enroll.Deps, r enroll.Request) (enroll.Result, error) {
				mustWrite(t, out, []byte(other))
				return prevCreate(ctx, d, r)
			}
			enrollReissue = func(ctx context.Context, d enroll.Deps, addr sap.Address, key string) (enroll.Result, error) {
				mustWrite(t, out, []byte(other))
				return prevReissue(ctx, d, addr, key)
			}
			so, se, code := h.run(args...)
			baks := bakFiles(t, out)
			if code != 0 || len(baks) != 1 || string(mustRead(t, baks[0])) != other || !strings.Contains(se, "backed up") {
				t.Fatalf("%d %q %q %v", code, so, se, baks)
			}
			if got, _, err := epOutUser(out, a, true); err != nil || got != pub || !gone(t, out+".pending") {
				t.Errorf("the output holds %q, want %q (%v)", got, pub, err)
			}
		})
	}
}

// A command that fails after the old file was moved prints nothing on stderr with --json, and its error names the
// backup: a failed write, a result that could not be confirmed and a run another reissue overtook.
func TestEndpointFailureAfterABackupUnderJSON(t *testing.T) {
	for name, c := range map[string]struct {
		verb string
		fail func(h *fleetEnv, a sap.Address, out string)
		says string
	}{
		"create, not written": {"create", func(_ *fleetEnv, _ sap.Address, out string) {
			epAfterEnroll = func() { mustWrite(t, out, []byte("newer\n")) }
		}, "appeared while the command ran"},
		"reissue, not written": {"reissue", func(_ *fleetEnv, _ sap.Address, out string) {
			epAfterEnroll = func() { mustWrite(t, out, []byte("newer\n")) }
		}, "appeared while the command ran"},
		"reissue, not confirmed": {"reissue", func(*fleetEnv, sap.Address, string) {
			epVerifyFail = func() error { return errors.New("no answer") }
		}, "could not be confirmed"},
		"reissue, superseded": {"reissue", func(h *fleetEnv, a sap.Address, _ string) {
			epBeforeVerify = func() {
				rec, _ := h.record(a)
				_, other := h.e.Mint(h.t, ad("other"))
				if _, err := h.adminOf().SetUser(context.Background(), a, h.e.Account, rec.User, other); err != nil {
					h.t.Error(err)
				}
			}
		}, "another reissue changed"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			a := ad("json")
			if c.verb == "reissue" {
				h.seed(a)
			}
			p := filepath.Join(t.TempDir(), "j.join")
			mustWrite(t, p, []byte("old\n"))
			t.Cleanup(func() { epAfterEnroll, epVerifyFail, epBeforeVerify = nil, nil, nil })
			c.fail(h, a, p)
			so, se, code := h.run("endpoint", c.verb, a.String(), "--out", p, "--json")
			baks := bakFiles(t, p)
			var e struct{ Error string }
			if err := json.Unmarshal([]byte(so), &e); err != nil || code != 1 || se != "" || len(baks) != 1 {
				t.Fatalf("%d %q %q %v %v", code, so, se, baks, err)
			}
			if !strings.Contains(e.Error, c.says) || !strings.Contains(e.Error, "the old file is "+baks[0]) {
				t.Errorf("the error: %q", e.Error)
			}
		})
	}
}
