package testenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTempRootRemovesReadOnlyFolders(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()) // restored after the test
	cleanup, err := TempRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "x-")
	if err != nil {
		t.Fatal(err)
	}
	ro := filepath.Join(dir, "mod")
	if err := os.Mkdir(ro, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "f"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Fatalf("the temp root is still there: %v", err)
	}
}
