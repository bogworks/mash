package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// BackupTimeFormat is the UTC time layout of a backup's name: <name>.bak.20060102T150405Z.
const BackupTimeFormat = "20060102T150405Z"

// backupNow is the clock BackupAside names a backup by; a test replaces it.
var backupNow = time.Now

// BackupAside renames the file at path to <path>.bak.<UTC time> in the same folder and returns the backup's path. It
// is how a file that is about to be replaced is kept (decision 330): never for a private key, which is never replaced.
// Nothing is left at path, so the caller writes the new file only where there is none. An existing backup is never
// overwritten: the name is reserved first, and one taken in the same second gets a numeric suffix (.1, .2, ...). A
// regular file is set to mode 0600; a symbolic link is moved as a link. The folder is synced to disk. An error after
// the rename comes with the backup's path, and names it.
func BackupAside(path string) (string, error) {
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
		err = dst.Close()
		if err == nil {
			err = os.Rename(path, name)
		}
		if err != nil {
			_ = os.Remove(name) // the empty reservation this call made
			return "", fmt.Errorf("back up %s: %w", path, err)
		}
		fi, err := os.Lstat(name)
		if err == nil && fi.Mode().IsRegular() {
			err = os.Chmod(name, 0o600)
		}
		if err == nil {
			err = syncFolder(filepath.Dir(name))
		}
		if err != nil {
			return name, fmt.Errorf("back up %s to %s: %w", path, name, err)
		}
		return name, nil
	}
	return "", fmt.Errorf("back up %s: every backup name for this second is taken", path)
}

// syncFolder fsyncs the folder at path so a renamed entry in it survives power loss.
func syncFolder(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
