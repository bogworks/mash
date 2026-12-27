package delivery

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// DirAccessible is whether this process can write to dir and search it (a directory it cannot search cannot take a new entry), by asking the system without writing anything (the hook record
// lives in the same directory, so an unwritable one cannot say so itself). Exported as a var so that a test sets it: a chmod does
// not block a root test.
var DirAccessible = func(dir string) bool { return unix.Access(dir, unix.W_OK|unix.X_OK) == nil }

// SpoolFolderUnwritable is true when this process cannot create or write dir, decided without writing anything: the
// nearest existing path component is not a directory (a file or a dangling link in the way, where mkdir fails though
// access on an ancestor would pass), or it is not writable.
func SpoolFolderUnwritable(dir string) bool {
	for p := dir; ; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil {
			if !fi.IsDir() {
				return true
			}
			return !DirAccessible(p)
		}
		if _, err := os.Lstat(p); err == nil { // a link that points nowhere
			return true
		}
		if filepath.Dir(p) == p {
			return true
		}
	}
}
