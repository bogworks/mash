package main

// What every fixture would otherwise make again for itself: the tag signing key pair and the release target builds.
// They are made once per test process; each test gets its own copy of the bytes, so what one test changes no other
// test sees.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bogworks/mash/internal/release"
)

// noKeygen ends a test that could not make a key with ssh-keygen. A developer's machine (CI is not set) skips it only
// when there is no ssh-keygen at all. Every other failure, and any failure in CI, fails the test, so the signature
// tests cannot silently stop running.
func noKeygen(t *testing.T, err error, out []byte) {
	t.Helper()
	if os.Getenv("CI") == "" && errors.Is(err, exec.ErrNotFound) {
		t.Skipf("no ssh-keygen to make a signing key: %v\n%s", err, out)
	}
	t.Fatalf("ssh-keygen could not make a signing key: %v\n%s", err, out)
}

type keyBytes struct{ priv, pub []byte }

var (
	keysMu sync.Mutex
	keys   = map[string]keyBytes{} // by comment
)

// fixtureKey writes a copy of the process's key pair with this comment to path and path.pub. A test that needs a key
// other than the fixture's makes its own (newSumsKey).
func fixtureKey(t *testing.T, path, comment string) {
	t.Helper()
	keysMu.Lock()
	defer keysMu.Unlock()
	k, ok := keys[comment]
	if !ok {
		p := filepath.Join(t.TempDir(), "k")
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", p, "-C", comment).CombinedOutput(); err != nil {
			noKeygen(t, err, out)
		}
		var err error
		if k.priv, err = os.ReadFile(p); err != nil {
			t.Fatal(err)
		}
		if k.pub, err = os.ReadFile(p + ".pub"); err != nil {
			t.Fatal(err)
		}
		keys[comment] = k
	}
	if err := os.WriteFile(path, k.priv, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".pub", k.pub, 0o644); err != nil {
		t.Fatal(err)
	}
}

// buildKey is everything a target build depends on: the gate (and ourBuilds) build only a clean tree at commit
// (release.CheckSource), so the commit stands for the source. flags are the linker flags the build really gets.
type buildKey struct{ commit, goos, goarch, version, program, toolchain, flags string }

var (
	buildsMu sync.Mutex
	builds   = map[buildKey][]byte{}
)

// buildLocks holds a mutex for each buildKey: of the parallel tests that want one build, one makes it and the others
// wait for it.
var buildLocks sync.Map

func targetKey(src, out, goos, goarch, version, commit string) (buildKey, error) {
	k := buildKey{commit: commit, goos: goos, goarch: goarch, version: version, program: filepath.Base(out)}
	flags, err := release.SourceBuildFlags(src, version, commit)
	if err != nil {
		return k, err
	}
	k.flags = strings.Join(flags, " ")
	env := release.BuildEnv(nil, goos, goarch)
	i := slices.IndexFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "GOTOOLCHAIN=") })
	k.toolchain = env[i]
	return k, nil
}

// cachedBuild writes the earlier build for k to out, as its own file, and returns its hash; false when there is none.
func cachedBuild(k buildKey, out string) (string, bool, error) {
	buildsMu.Lock()
	b, ok := builds[k]
	buildsMu.Unlock()
	if !ok {
		return "", false, nil
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return "", false, err
	}
	if err := writeExec(out, b); err != nil {
		return "", false, err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), true, nil
}

// memoBuild is the Options.build of a fixture: release.BuildCmd, run once per process for each target build. A host
// build (no goos, no goarch) is the reproducibility and version check of the candidate and is always a real build.
// A test of the gate's own target builds calls realBuilds.
func memoBuild(ctx context.Context, src, out, goos, goarch, version, commit string) (string, error) {
	host := goos == "" && goarch == ""
	k, err := targetKey(src, out, goos, goarch, version, commit)
	if err != nil {
		return "", err
	}
	if !host {
		l, _ := buildLocks.LoadOrStore(k, &sync.Mutex{})
		mu := l.(*sync.Mutex)
		mu.Lock()
		defer mu.Unlock() // a build that failed is not cached: the next to hold the lock builds for itself
		if sum, ok, err := cachedBuild(k, out); ok || err != nil {
			return sum, err
		}
	}
	sum, err := release.BuildCmd(ctx, src, out, goos, goarch, version, commit, k.program)
	if err != nil || host {
		return sum, err
	}
	b, err := os.ReadFile(out)
	if err != nil {
		return "", err
	}
	buildsMu.Lock()
	builds[k] = b
	buildsMu.Unlock()
	return sum, nil
}

// realBuilds makes the gate under test build every target itself, as it does outside the tests.
func (f *fixture) realBuilds() { f.o.build = nil }
