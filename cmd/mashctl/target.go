package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/bogworks/mash/internal/config"
)

// maskURL hides the userinfo of a server URL, so it is never printed.
func maskURL(u string) string { return config.RedactURL(u) }

// getsid is the session id of this process; a test replaces it. Where it fails, the warnings print every time.
var getsid = sysGetsid

// targetMarkerAge is how old a marker is before the next one removes it.
const targetMarkerAge = 7 * 24 * time.Hour

// announceTarget acts before a verb connects to a server or changes anything. It prints a warning to stderr when an
// environment variable overrode a different config.json value, and one more when the shell looks like it is inside an
// endpoint session whose own server that is. It only informs: it never refuses. The warnings print once per terminal
// session, and again when a value they name changes; a marker file in the state folder remembers what was shown.
// --detail (detail) always prints them and reads and writes no marker.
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
	marker := targetMarker(cfg.StateDir, warn.Bytes())
	if marker != "" {
		if _, err := os.Lstat(marker); err == nil {
			return
		}
	}
	stderr.Write(warn.Bytes())
	if marker != "" {
		writeTargetMarker(marker)
	}
}

// targetMarker is the marker file for this session and these warning lines, or "" when there is none to use. The name
// holds the session id and the first 16 hex digits of a hash of the session id and the lines, never the lines themselves.
func targetMarker(stateDir string, warnings []byte) string {
	if stateDir == "" {
		return ""
	}
	sid, err := getsid()
	if err != nil {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d\n", sid)
	h.Write(warnings)
	return filepath.Join(stateDir, "mashctl-target", strconv.Itoa(sid)+"-"+hex.EncodeToString(h.Sum(nil))[:16])
}

// writeTargetMarker makes the marker and removes the ones older than a week from its folder. It is best effort: an
// error means the warnings print again next time, and never fails the command.
func writeTargetMarker(marker string) {
	dir := filepath.Dir(marker)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Type() != 0 { // a plain file only
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > targetMarkerAge {
			os.Remove(filepath.Join(dir, e.Name())) // a file of this folder, listed by its exact name
		}
	}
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
		fmt.Fprintf(stderr, "warning: %s (%s) overrides config.json's %s (%s); mashctl is acting on %s. These MASH_* variables belong to the endpoint session you may be inside; unset them to use config.json.\n",
			src, cur, key, fileVal, cur)
	}
	if cfg.Source["servers"] == "MASH_SERVER" && env("MASH_LAUNCH_TOKEN") != "" {
		fmt.Fprintf(stderr, "warning: MASH_LAUNCH_TOKEN is set, so this shell looks like it is inside a mash session, and %s (MASH_SERVER) is that session's own server. To act on another server, run outside the session or with `env -u MASH_SERVER ...` (and the other MASH_* variables) and config.json.\n", maskURL(cfg.URL))
	}
}
