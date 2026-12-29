package rig

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

// The shapes of REQ-008. None starts with a word boundary: in a JSON file a secret may follow the two characters of an
// escaped newline.
var leakShapes = []struct {
	kind string
	re   *regexp.Regexp
}{
	// An NKey seed: S, the kind of key, then base32. The character before rules out the tail of a public key.
	{"seed", regexp.MustCompile(`(^|[^A-Z2-7])S[OANCUX][A-Z2-7]{52,}`)},
	// A JWT, the token of a credentials file.
	{"token", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+`)},
	{"credentials file", regexp.MustCompile(`-----BEGIN (NATS USER JWT|USER NKEY SEED)-----`)},
	// The whole block, so that Redact takes the key and not only its first line; without an END, all that follows.
	{"private key", regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|\z)`)},
}

// Leak names a file and the kind of secret shape found in it. It never holds the match.
type Leak struct {
	File string
	Kind string
}

// ScanFiles looks for seed and token shapes in the files, and in every regular file under the directories, of paths.
// A path that cannot be read is an error: a file that was not looked at is not clean.
func ScanFiles(paths ...string) ([]Leak, error) {
	var leaks []Leak
	for _, root := range paths {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			// A named path is read whatever it is; under a directory, only regular files are.
			if d.IsDir() || (p != root && !d.Type().IsRegular()) {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, k := range ScanBytes(b) {
				leaks = append(leaks, Leak{File: p, Kind: k})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return leaks, nil
}

// ScanBytes returns the kinds of secret shape in b, for output that is not in a file.
func ScanBytes(b []byte) []string {
	var kinds []string
	for _, s := range leakShapes {
		if s.re.Match(b) {
			kinds = append(kinds, s.kind)
		}
	}
	return kinds
}

// Redact replaces every secret shape in s.
func Redact(s string) string {
	for _, sh := range leakShapes {
		s = sh.re.ReplaceAllString(s, "["+sh.kind+" removed]")
	}
	return s
}
