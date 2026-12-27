package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func fixedClock(t *testing.T, at time.Time) {
	t.Helper()
	old := backupNow
	backupNow = func() time.Time { return at }
	t.Cleanup(func() { backupNow = old })
}

func TestBackupAsideNameModeAndBytes(t *testing.T) {
	fixedClock(t, time.Date(2026, 12, 1, 9, 8, 7, 0, time.FixedZone("x", 3600)))
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte("old bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	bak, err := BackupAside(p)
	if err != nil {
		t.Fatal(err)
	}
	if want := p + ".bak.20261201T080807Z"; bak != want {
		t.Fatalf("name %q, want %q (UTC)", bak, want)
	}
	if !regexp.MustCompile(`\.bak\.\d{8}T\d{6}Z$`).MatchString(bak) {
		t.Errorf("name %q has the wrong form", bak)
	}
	fi, err := os.Stat(bak)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(bak); string(b) != "old bytes" {
		t.Errorf("backup holds %q", b)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Errorf("the original is still there: %v", err)
	}
}

func TestBackupAsideNeverOverwritesABackup(t *testing.T) {
	fixedClock(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	dir := t.TempDir()
	p := filepath.Join(dir, "a.creds")
	var made []string
	for i, content := range []string{"one", "two", "three"} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		bak, err := BackupAside(p)
		if err != nil {
			t.Fatalf("backup %d: %v", i, err)
		}
		made = append(made, bak)
	}
	want := []string{p + ".bak.20261201T000000Z", p + ".bak.20261201T000000Z.1", p + ".bak.20261201T000000Z.2"}
	for i, w := range want {
		if made[i] != w {
			t.Errorf("backup %d is %q, want %q", i, made[i], w)
		}
		if b, _ := os.ReadFile(w); string(b) != []string{"one", "two", "three"}[i] {
			t.Errorf("%s holds %q", w, b)
		}
	}
}

func TestBackupAsideMovesALinkAsALink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	if err := os.WriteFile(target, []byte("the target"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	was, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	bak, err := BackupAside(link)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(bak, link+".bak.") {
		t.Errorf("backup %q is not named after the link", bak)
	}
	if got, err := os.Readlink(bak); err != nil || got != target {
		t.Errorf("the backup is not the link: %q %v", got, err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("the link is still there: %v", err)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode() != was.Mode() {
		t.Errorf("the target changed: %v %v", fi, err)
	}
}

func TestBackupAsideRefusesWhatIsNotAFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := BackupAside(dir); err == nil {
		t.Error("a directory was backed up")
	}
	if _, err := BackupAside(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing file was backed up")
	}
	if left, _ := filepath.Glob(dir + "*.bak.*"); len(left) != 0 {
		t.Errorf("a reservation was left: %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.bak.*")); len(left) != 0 {
		t.Errorf("a reservation was left: %v", left)
	}
}

// BackupCopy leaves the original where it is, never overwrites a backup, and reads through a link.
func TestBackupCopy(t *testing.T) {
	fixedClock(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	if err := os.WriteFile(target, []byte("old bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil { // whatever the umask
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	for i, p := range []string{target, target, link} {
		bak, err := BackupCopy(p)
		if err != nil {
			t.Fatal(err)
		}
		want := p + ".bak.20261201T000000Z"
		if i == 1 {
			want += ".1"
		}
		if bak != want {
			t.Errorf("name %q, want %q", bak, want)
		}
		if fi, err := os.Lstat(bak); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", bak, fi, err)
		}
		if b, _ := os.ReadFile(bak); string(b) != "old bytes" {
			t.Errorf("%s holds %q", bak, b)
		}
	}
	if fi, err := os.Lstat(target); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("the original: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(target); string(b) != "old bytes" {
		t.Errorf("the original holds %q", b)
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Errorf("the link changed: %q %v", got, err)
	}
	for _, p := range []string{dir, filepath.Join(dir, "missing")} {
		if _, err := BackupCopy(p); err == nil {
			t.Errorf("%s was backed up", p)
		}
	}
}
