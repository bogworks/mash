//go:build unix

package ctlkeys

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// otherUser makes the process look like it runs as another uid: a file owned by a different user cannot be made
// without root.
func otherUser(t *testing.T) {
	t.Helper()
	old := geteuid
	geteuid = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { geteuid = old })
}

// A symlink to a perfectly good 0600 seed is warned about and followed.
func TestReadSeedFollowsSymlinkWithWarning(t *testing.T) {
	w := captureWarn(t)
	a, dir := newStore(t)
	a.InitAccount()
	real := filepath.Join(dir, "account.nk")
	link := filepath.Join(t.TempDir(), "link.nk")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		kp, err := readSeed(link, accountKind)
		if err != nil {
			t.Fatalf("got %v, %v", kp, err)
		}
		kp.Wipe()
	}
	if got := w.String(); strings.Count(got, "warning: seed file "+link+" is a symlink") != 1 || strings.Count(got, "\n") != 1 {
		t.Fatalf("want one warning, got %q", got)
	}
	if kp, err := readSeed(real, accountKind); err != nil {
		t.Fatalf("the real file: %v", err)
	} else {
		kp.Wipe()
	}
}

func TestReadSeedRefusesAForeignOwner(t *testing.T) {
	w := captureWarn(t)
	a, dir := newStore(t)
	a.InitAccount()
	otherUser(t)
	p := filepath.Join(dir, "account.nk")
	kp, err := readSeed(p, accountKind)
	if kp != nil || err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Fatalf("seed: got %v, %v", kp, err)
	}
	if _, _, err := a.Account(); err == nil {
		t.Fatal("Account read a foreign-owned seed")
	}
	// A foreign-owned key folder is a warning, once, and the store opens.
	for i := 0; i < 2; i++ {
		if _, err := checkDir(dir); err != nil {
			t.Fatalf("dir: got %v", err)
		}
		if _, err := Open(dir, ""); err != nil {
			t.Fatalf("Open refused a foreign-owned directory: %v", err)
		}
	}
	if got := w.String(); strings.Count(got, "warning: key folder "+dir+" is owned by uid") != 1 || strings.Count(got, "\n") != 1 {
		t.Fatalf("want one owner warning, got %q", got)
	}
	// The lock file the real user made is not owned by the fake uid: that stays a refusal.
	if _, err := a.Lock(time.Millisecond); err != nil && !strings.Contains(err.Error(), "owned by uid") {
		t.Fatalf("Lock: %v", err)
	}
	// Create the lock file as the real user, then look at it as another one: the directory check passes only
	// when the owner matches, so test the file check alone.
	geteuid = os.Geteuid
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	fi, _ := os.Stat(filepath.Join(dir, lockName))
	otherUser(t)
	if err := ownerErr(fi, lockName, "lock file"); err == nil || !strings.Contains(err.Error(), "lock file") {
		t.Fatalf("lock file owner: got %v", err)
	}
}

func TestReadSeedKeepsSeedOutOfErrors(t *testing.T) {
	a, dir := newStore(t)
	a.InitAccount()
	p := filepath.Join(dir, "account.nk")
	b, _ := os.ReadFile(p)
	seed := strings.TrimSpace(string(b))
	// A user seed in an account file, with surrounding whitespace the bytes path trims.
	if err := os.WriteFile(p, []byte("\n  "+seed[:len(seed)-1]+"\t \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := readSeed(p, accountKind)
	if err == nil || strings.Contains(err.Error(), seed[:20]) {
		t.Fatalf("got %v", err)
	}
	if err := os.WriteFile(p, []byte("\n  "+seed+" \r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kp, err := readSeed(p, accountKind)
	if err != nil {
		t.Fatalf("a seed with surrounding whitespace: %v", err)
	}
	kp.Wipe()
	if err := os.WriteFile(p, make([]byte, maxSeedFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSeed(p, accountKind); err == nil || !strings.Contains(err.Error(), "does not hold a valid") {
		t.Fatalf("oversized file: got %v", err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSeed(p, accountKind); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty file: got %v", err)
	}
}

func TestLockFollowsASymlinkedLockFileWithWarning(t *testing.T) {
	w := captureWarn(t)
	a, dir := newStore(t)
	a.InitAccount()
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Symlink(target, filepath.Join(dir, lockName)); err != nil {
		t.Fatal(err)
	}
	unlock, err := a.Lock(time.Millisecond)
	if err != nil {
		t.Fatalf("got %v", err)
	}
	// the lock is really held: a second taker waits out and is refused
	if _, err := a.Lock(time.Millisecond); !errors.Is(err, ErrLocked) {
		t.Fatalf("the second lock: %v", err)
	}
	unlock()
	if _, err := os.Lstat(target); err != nil {
		t.Fatalf("the lock was not taken on the file the link points to: %v", err)
	}
	if !strings.Contains(w.String(), "warning: lock file "+filepath.Join(dir, lockName)+" is a symlink") {
		t.Fatalf("no warning: %q", w.String())
	}
}

func TestCheckParentDir(t *testing.T) {
	w := captureWarn(t)
	d := t.TempDir()
	os.Chmod(d, 0o700)
	if err := CheckParentDir(d); err != nil || w.String() != "" {
		t.Fatalf("%v %q", err, w.String())
	}
	if err := os.Chmod(d, 0o757); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := CheckParentDir(d); err != nil {
			t.Fatalf("other-writable refused: %v", err)
		}
	}
	if got := w.String(); strings.Count(got, "writable by every user") != 1 || strings.Count(got, "\n") != 1 {
		t.Fatalf("other-writable: want one warning, got %q", got)
	}
	os.Chmod(d, 0o700)
	w.Reset()
	link := filepath.Join(t.TempDir(), "l")
	os.Symlink(d, link)
	if err := CheckParentDir(link); err != nil || !strings.Contains(w.String(), "folder "+link+" is a symlink") {
		t.Fatalf("symlink: got %v %q", err, w.String())
	}
	w.Reset()
	otherUser(t)
	if err := CheckParentDir(d); err != nil || !strings.Contains(w.String(), "folder "+d+" is owned by uid") {
		t.Fatalf("foreign owner: got %v %q", err, w.String())
	}
}

func TestCheckStrictParentDir(t *testing.T) {
	d := t.TempDir()
	for _, mode := range []os.FileMode{0o700, 0o755, 0o750} {
		os.Chmod(d, mode)
		if err := CheckStrictParentDir(d); err != nil {
			t.Fatalf("mode %04o: %v", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o770, 0o775, 0o720, 0o777, 0o757} {
		os.Chmod(d, mode)
		if err := CheckStrictParentDir(d); err == nil || !strings.Contains(err.Error(), "chmod go-w "+d) {
			t.Fatalf("mode %04o: got %v", mode, err)
		}
	}
	os.Chmod(d, 0o700)
	link := filepath.Join(t.TempDir(), "l")
	os.Symlink(d, link)
	if err := CheckStrictParentDir(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink: got %v", err)
	}
	if err := CheckStrictParentDir(filepath.Join(d, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: got %v", err)
	}
	otherUser(t)
	if err := CheckStrictParentDir(d); err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Fatalf("foreign owner: got %v", err)
	}
}

func TestGroupKeyIsKeptBesideTheZoneKeysAndNeverOverwritten(t *testing.T) {
	a, err := Open(filepath.Join(t.TempDir(), "keys"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.GroupKey("foo.c", false); !errors.Is(err, ErrNoGroupKey) {
		t.Fatalf("missing: %v", err)
	}
	k1, err := a.GroupKey("foo.c", true)
	if err != nil {
		t.Fatal(err)
	}
	p1, _ := k1.PublicKey()
	k2, err := a.GroupKey("foo.c", true)
	if err != nil {
		t.Fatal(err)
	}
	if p2, _ := k2.PublicKey(); p1 != p2 {
		t.Error("a second create replaced the key")
	}
	fi, err := os.Stat(filepath.Join(a.dir, "groups", "foo.c.nk"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	for _, bad := range []string{"", "foo", "foo.c.core", "../x.c", "foo.", ".c", "Foo.c", "foo/x.c"} {
		if _, err := a.GroupKey(bad, true); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestEndpointKeyIsKeptInItsOwnDirAndNeverOverwritten(t *testing.T) {
	a, err := Open(filepath.Join(t.TempDir(), "keys"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.EndpointKey("foo.c.core", false); !errors.Is(err, ErrNoEndpointKey) {
		t.Fatalf("missing: %v", err)
	}
	k1, err := a.EndpointKey("foo.c.core", true)
	if err != nil {
		t.Fatal(err)
	}
	p1, _ := k1.PublicKey()
	k2, err := a.EndpointKey("foo.c.core", true)
	if err != nil {
		t.Fatal(err)
	}
	if p2, _ := k2.PublicKey(); p1 != p2 {
		t.Error("a second create replaced the key")
	}
	fi, err := os.Stat(filepath.Join(a.dir, "endpoints", "foo.c.core.nk"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	di, err := os.Stat(filepath.Join(a.dir, "endpoints"))
	if err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("%v %v", di, err)
	}
}

func TestEndpointKeyBadNamesAreRefusedBeforeAnyFileAccess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keys")
	a, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "foo", "foo.c", "foo.c.core.x", "../x.c.d", "foo..core", ".c.core", "Foo.c.core", "foo/x.c.d", "foo.c.core/../../x", "foo.c.", strings.Repeat("a", 33) + ".c.d"} {
		for _, create := range []bool{true, false} {
			if _, err := a.EndpointKey(bad, create); err == nil || errors.Is(err, ErrNoEndpointKey) {
				t.Errorf("%q create=%v: %v", bad, create, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "endpoints")); err == nil {
		t.Error("a refused name made the endpoints directory")
	}
}

func TestEndpointKeyWrongModeIsRefused(t *testing.T) {
	a, err := Open(filepath.Join(t.TempDir(), "keys"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.EndpointKey("foo.c.core", true); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(a.dir, "endpoints", "foo.c.core.nk")
	if err := os.Chmod(f, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.EndpointKey("foo.c.core", false); err == nil {
		t.Error("a key file with mode 0644 was accepted")
	}
	if _, err := a.EndpointPublics(); err == nil {
		t.Error("EndpointPublics accepted a key file with mode 0644")
	}
}

func TestEndpointPublicsListsEveryEndpointAndNotGroups(t *testing.T) {
	a, err := Open(filepath.Join(t.TempDir(), "keys"), "")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.EndpointPublics(); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
	want := map[string]string{}
	for _, n := range []string{"foo.c.core", "foo.c.edge", "bar.d.core"} {
		k, err := a.EndpointKey(n, true)
		if err != nil {
			t.Fatal(err)
		}
		want[n], _ = k.PublicKey()
	}
	if _, err := a.GroupKey("foo.c", true); err != nil {
		t.Fatal(err)
	}
	got, err := a.EndpointPublics()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for n, p := range want {
		if got[n] != p {
			t.Errorf("%s: %q want %q", n, got[n], p)
		}
	}
}
