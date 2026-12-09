package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
)

// maskURL hides the userinfo of a server URL, so it is never printed.
func maskURL(u string) string { return config.RedactURL(u) }

// getsid is the session id of this process; a test replaces it. Where it fails, the warnings print every time.
var getsid = sysGetsid

// sessionIdentity names the session with the given id so that a reused id (after a reboot, or when the kernel hands
// the number out again) is told apart: the boot id and the start time of the session leader. A test replaces it. Where
// the files it reads do not exist (not Linux) it returns "", and then only the hash of the warning text decides.
var sessionIdentity = sysSessionIdentity

// targetMarkerAge is how old a marker is before the next one removes it.
const targetMarkerAge = 7 * 24 * time.Hour

// targetMarkerDir is the folder under the state folder that holds the markers.
const targetMarkerDir = "mashctl-target"

// announceTarget acts before a verb connects to a server or changes anything. It prints a warning to stderr when an
// environment variable overrode a different config.json value, and one more when the shell looks like it is inside an
// endpoint session whose own server that is. It only informs: it never refuses. The warnings print once per terminal
// session, and again when a value they name changes; one marker file per session id in the state folder remembers the
// session's identity and a hash of the last warning shown. Two commands that start at the same moment may both print;
// that is accepted. --detail (detail) always prints them and reads and writes no marker.
func announceTarget(cfg config.Config, env func(string) string, stderr io.Writer, detail bool) {
	var warn bytes.Buffer
	collectTargetWarnings(cfg, env, &warn)
	if warn.Len() == 0 {
		return
	}
	if detail {
		stderr.Write(warn.Bytes())
		return
	}
	dir, name, content := targetMarker(cfg.StateDir, warn.Bytes())
	if dir == "" {
		stderr.Write(warn.Bytes())
		return
	}
	marker := filepath.Join(dir, name)
	if fi, err := os.Lstat(marker); err == nil && fi.Mode().IsRegular() {
		if got, err := os.ReadFile(marker); err == nil && string(got) == content {
			return
		}
	}
	stderr.Write(warn.Bytes())
	writeTargetMarker(dir, name, content)
}

// targetMarker is the marker folder, the marker's name (the decimal session id) and what the marker holds now: the
// session identity, a newline, the hex sha256 of the warning lines, a newline. The lines themselves are never stored.
// The folder is "" when no marker can be used: no state folder, no session id, or a marker folder that exists and is
// not a plain directory (a link, say), which is left alone.
func targetMarker(stateDir string, warnings []byte) (dir, name, content string) {
	if stateDir == "" {
		return "", "", ""
	}
	sid, err := getsid()
	if err != nil {
		return "", "", ""
	}
	dir = filepath.Join(stateDir, targetMarkerDir)
	if fi, err := os.Lstat(dir); err == nil {
		if !fi.IsDir() {
			return "", "", ""
		}
	} else if !os.IsNotExist(err) {
		return "", "", ""
	}
	sum := sha256.Sum256(warnings)
	return dir, strconv.Itoa(sid), sessionIdentity(sid) + "\n" + hex.EncodeToString(sum[:]) + "\n"
}

// writeTargetMarker makes the marker (written under a temporary name in the folder, then renamed over the old one) and
// removes the old markers from the folder. It is best effort: an error means the warnings print again next time, and
// never fails the command.
func writeTargetMarker(dir, name, content string) {
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
	}
	tmp := filepath.Join(dir, "tmp-"+strconv.Itoa(os.Getpid()))
	os.Remove(tmp) // a leftover of this exact name
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return
	}
	_, werr := f.WriteString(content)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil || os.Rename(tmp, filepath.Join(dir, name)) != nil {
		os.Remove(tmp)
		return
	}
	removeOldMarkers(dir)
}

// removeOldMarkers removes from dir the plain files whose names are all ASCII digits and that are older than a week.
func removeOldMarkers(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Type() != 0 || !allDigits(e.Name()) { // a plain file named by a session id only
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > targetMarkerAge {
			os.Remove(filepath.Join(dir, e.Name())) // a file of this folder, listed by its exact name
		}
	}
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// statStartTime is field 22 (starttime) of a /proc/<pid>/stat line. The command name, field 2, sits in parentheses and
// may hold spaces and parentheses, so the fields are counted from after the last ')'.
func statStartTime(stat string) (string, error) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return "", errors.New("no command name in stat line")
	}
	f := strings.Fields(stat[i+1:]) // f[0] is field 3
	if len(f) < 20 {
		return "", errors.New("short stat line")
	}
	return f[19], nil
}

// collectTargetWarnings writes the warning lines that apply to w.
func collectTargetWarnings(cfg config.Config, env func(string) string, stderr io.Writer) {
	// The override warning names the endpoint session the shell may be inside, so it is given when an endpoint launch
	// token is set, or when MASH_ENDPOINT comes from the environment while config.json names servers (the shell's
	// endpoint is not the one config.json describes). A central host sets neither, and its MASH_SERVER list is meant.
	inSession := env("MASH_LAUNCH_TOKEN") != "" || (cfg.Source["endpoint"] == config.SourceKeys["endpoint"] && cfg.FileValues["servers"] != "")
	for _, key := range []string{"servers", "endpoint", "admin_creds", "ca"} {
		if !inSession {
			break
		}
		src, fileVal := cfg.Source[key], cfg.FileValues[key]
		if src != config.SourceKeys[key] || fileVal == "" {
			continue
		}
		endpoint := ""
		if cfg.Name != "" {
			endpoint = cfg.Owner + "." + cfg.Group + "." + cfg.Name
		}
		cur := map[string]string{"servers": cfg.URL, "endpoint": endpoint, "admin_creds": cfg.AdminCreds, "ca": cfg.TLSCA}[key]
		if cur == fileVal {
			continue
		}
		if key == "servers" {
			cur, fileVal = maskURL(cur), maskURL(fileVal)
		}
		fmt.Fprintln(stderr, cliframe.Fold(fmt.Sprintf("warning: %s (%s) overrides config.json's %s (%s); mashctl is acting on %s. These MASH_* variables belong to the endpoint session you may be inside; unset them to use config.json.",
			src, cur, key, fileVal, cur)))
	}
	if cfg.Source["servers"] == "MASH_SERVER" && env("MASH_LAUNCH_TOKEN") != "" {
		fmt.Fprintln(stderr, cliframe.Fold(fmt.Sprintf("warning: MASH_LAUNCH_TOKEN is set, so this shell looks like it is inside a mash session, and %s (MASH_SERVER) is that session's own server.", maskURL(cfg.URL))))
		fmt.Fprintln(stderr, cliframe.Fold("  To act on another server, run outside the session, or unset MASH_SERVER and the other MASH_* variables to use config.json."))
	}
}
