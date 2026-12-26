//go:build unix

package config

import (
	"os"
)

// checkConfigMode warns about a config.json that anyone can write: it names the server, the credentials and the TLS
// files mash trusts, so the warning says how to fix it and loading goes ahead. The owner is deliberately not checked,
// since a config map is often a symlink owned by another uid.
func checkConfigMode(path string, warn func(string, ...any)) {
	fi, err := os.Stat(path)
	if err != nil {
		return
	}
	if mode := fi.Mode().Perm(); mode&0o002 != 0 {
		warn("%s has mode %04o: it is writable by every user, and it names the server and the files mash trusts. Run: chmod go-w %s", path, mode, path)
	}
}
