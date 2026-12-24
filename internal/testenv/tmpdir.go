package testenv

import (
	"io/fs"
	"os"
	"path/filepath"
)

// TempRoot points TMPDIR at a new folder, for a TestMain: what the package's tests and the code under test make with
// os.MkdirTemp("", ...) lands there, and cleanup removes all of it, whether or not the code under test keeps it for an
// operator. It is set once for the binary, since t.Setenv bars t.Parallel.
func TempRoot() (cleanup func() error, err error) {
	dir, err := os.MkdirTemp("", "mash-test-")
	if err != nil {
		return nil, err
	}
	if err := os.Setenv("TMPDIR", dir); err != nil {
		os.Remove(dir)
		return nil, err
	}
	return func() error { return removeTree(dir) }, nil
}

// removeTree removes dir, making its folders writable first: a Go module cache is read-only. What another user owns
// (a rootful container's files) cannot be removed, and is the error returned.
func removeTree(dir string) error {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil // RemoveAll reports what is left
	})
	return os.RemoveAll(dir)
}
