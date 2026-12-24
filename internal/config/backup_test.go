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
	if b, _ := os.ReadFile(p); string(b) != "old bytes" {
		t.Errorf("the original changed: %q", b)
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

func TestBackupAsideReadsThroughALinkAndNamesTheLink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	if err := os.WriteFile(target, []byte("the target"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	bak, err := BackupAside(link)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(bak, link+".bak.") {
		t.Errorf("backup %q is not named after the link", bak)
	}
	if fi, _ := os.Lstat(bak); fi.Mode()&os.ModeSymlink != 0 {
		t.Error("the backup is a link")
	}
	if b, _ := os.ReadFile(bak); string(b) != "the target" {
		t.Errorf("backup holds %q", b)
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
}

func TestWriteReplacing(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteReplacing(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	if b, _ := os.ReadFile(p); string(b) != "new" {
		t.Errorf("holds %q", b)
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Errorf("a temp file was left: %v", es)
	}
}
