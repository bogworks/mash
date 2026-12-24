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

// BackupAside renames the file at path to <path>.bak.<UTC time> in the same folder and returns the backup's path. It
// is how a file that is about to be replaced is kept (decision 330): never for a private key, which is never replaced.
// Nothing is left at path, so the caller writes the new file only where there is none. An existing backup is never
// overwritten: the name is reserved first, and one taken in the same second gets a numeric suffix (.1, .2, ...). A
// regular file is set to mode 0600; a symbolic link is moved as a link. The folder is synced to disk. An error after
// the rename comes with the backup's path, and names it.
func BackupAside(path string) (string, error) {
	dst, name, err := reserveBackup(path)
	if err != nil {
		return "", err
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

// BackupCopy is BackupAside for a caller that needs the file to stay at path (mash join, which replaces it in one
// step): it copies the bytes to the backup, mode 0600, synced with its folder, and leaves path as it is. A symbolic
// link is read through, so the backup holds its target's bytes and is named after the link. An error after the copy
// is whole comes with the backup's path.
func BackupCopy(path string) (string, error) {
	src, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	defer src.Close()
	if fi, err := src.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("back up %s: not a regular file", path)
	}
	dst, name, err := reserveBackup(path)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(dst, src)
	if err == nil {
		err = dst.Chmod(0o600)
	}
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(name) // the partial copy this call made
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	if err := syncFolder(filepath.Dir(name)); err != nil {
		return name, fmt.Errorf("back up %s to %s: %w", path, name, err)
	}
	return name, nil
}

// reserveBackup creates the backup file of path, empty and open for writing, under a name nothing had: an existing
// backup is never overwritten.
func reserveBackup(path string) (*os.File, string, error) {
	base := path + ".bak." + backupNow().UTC().Format(BackupTimeFormat)
	for i := 0; i < 10000; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s.%d", base, i)
		}
		f, err := OpenNoFollow(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return nil, "", fmt.Errorf("back up %s: %w", path, err)
		}
		return f, name, nil
	}
	return nil, "", fmt.Errorf("back up %s: every backup name for this second is taken", path)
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
