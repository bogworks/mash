package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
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
