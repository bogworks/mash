package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// BackupTimeFormat is the UTC time layout of a backup's name: <name>.bak.20060102T150405Z.
const BackupTimeFormat = "20060102T150405Z"

// backupNow is the clock BackupAside names a backup by; a test replaces it.
var backupNow = time.Now

// Notef prints a plain note on standard error (a line with no "warning:" prefix). A test replaces it.
var Notef = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

// BackupAside copies the file at path to <path>.bak.<UTC time> in the same folder (mode 0600) and returns the
// backup's path. It is how a file that is about to be replaced is kept (decision 330): never for a private key,
// which is never replaced. An existing backup is never overwritten: a name taken in the same second gets a numeric
// suffix (.1, .2, ...). A symbolic link is read through, so the backup holds the bytes of its target, and the
// backup is named after the link's own path. The backup is synced to disk and so is its folder.
func BackupAside(path string) (string, error) {
	src, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	defer src.Close()
	fi, err := src.Stat()
	if err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("back up %s: not a regular file", path)
	}
	base := path + ".bak." + backupNow().UTC().Format(BackupTimeFormat)
	for i := 0; i < 10000; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s.%d", base, i)
		}
		dst, err := OpenNoFollow(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", fmt.Errorf("back up %s: %w", path, err)
		}
		_, werr := io.Copy(dst, src)
		if werr == nil {
			werr = dst.Chmod(0o600)
		}
		if werr == nil {
			werr = dst.Sync()
		}
		if cerr := dst.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			_ = os.Remove(name) // the partial copy this call made
			return "", fmt.Errorf("back up %s: %w", path, werr)
		}
		if err := SyncFolder(filepath.Dir(name)); err != nil {
			return name, fmt.Errorf("back up %s: sync %s: %w", path, filepath.Dir(name), err)
		}
		return name, nil
	}
	return "", fmt.Errorf("back up %s: every backup name for this second is taken", path)
}

// WriteReplacing writes data to path with mode 0600, replacing what is there: a temp file in the same folder, synced,
// renamed over path (a rename replaces a symbolic link itself, never its target), and the folder synced. The caller
// backs the old file up first (BackupAside). The folder must exist.
func WriteReplacing(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return SyncFolder(filepath.Dir(path))
}

// SyncFolder fsyncs the folder at path so a new or renamed entry in it survives power loss.
func SyncFolder(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
