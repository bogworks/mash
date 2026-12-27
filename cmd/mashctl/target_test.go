package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
)

// testReadWait is readWait for the tests: their one local server answers in milliseconds, and each full-window read
// would otherwise wait its whole window (2 s applied, 5 s stored).
const testReadWait = 300 * time.Millisecond

// realWindows gives the test the production read windows until it ends, or until it calls the returned func. It is for
// a test about the window itself, a slow copy, a late server or more than one real server.
func realWindows(t *testing.T) (restore func()) {
	t.Helper()
	old := readWait
	readWait = 0
	restore = func() { readWait = old }
	t.Cleanup(restore)
	return restore
}

// TestMain sets the umask the folder check needs, and the short read wait, and removes what mashBin built.
func TestMain(m *testing.M) {
	readWait = testReadWait
	syscall.Umask(0o022) // the folder check refuses a group-writable folder; a 002 umask would make every test folder one
	code := m.Run()
	_ = os.RemoveAll(mashBinDir) // here, not deferred: os.Exit runs no deferred call
	os.Exit(code)
}

// atTerminal makes the tool print --json as it does at a terminal (indented) for the rest of the test. The tests capture
// output in a buffer, which is not a terminal, so without it they see the compact form of a pipe or a file (#1043).
func atTerminal(t *testing.T) {
	t.Helper()
	old := cliframe.IsTerminal
	cliframe.IsTerminal = func(io.Writer) bool { return true }
	t.Cleanup(func() { cliframe.IsTerminal = old })
}

// loadCfg is config.Load over a config dir holding the config.json body (none when ""), with env on top.
func loadCfg(t *testing.T, fileBody string, env map[string]string) (config.Config, func(string) string) {
	t.Helper()
	dir := t.TempDir()
	if fileBody != "" {
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(fileBody), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	all := map[string]string{"HOME": t.TempDir(), "MASH_CONFIG_DIR": dir}
	for k, v := range env {
		all[k] = v
	}
	get := func(k string) string { return all[k] }
	cfg, err := loadConfig(get, config.LookupFromFunc(get))
	if err != nil {
		t.Fatal(err)
	}
	return cfg, get
}

func announced(cfg config.Config, env func(string) string) string {
	var b bytes.Buffer
	announceTarget(cfg, env, &b, false)
	return unfold(b.String()) // a warning folds at 80 columns: the tests read its words, not where they fell
}

func announcedDetail(cfg config.Config, env func(string) string) string {
	var b bytes.Buffer
	announceTarget(cfg, env, &b, true)
	return unfold(b.String())
}

// fakeSid makes the session id n for the rest of the test.
func fakeSid(t *testing.T, n int) {
	t.Helper()
	old := getsid
	getsid = func() (int, error) { return n, nil }
	oldID := sessionIdentity
	sessionIdentity = func(int) string { return "boot/1" }
	t.Cleanup(func() { getsid = old; sessionIdentity = oldID })
}

// fakeIdentity makes the identity of every session id id for the rest of the test.
func fakeIdentity(t *testing.T, id string) {
	t.Helper()
	old := sessionIdentity
	sessionIdentity = func(int) string { return id }
	t.Cleanup(func() { sessionIdentity = old })
}

// oldFile makes the plain file p, 8 days old.
func oldFile(t *testing.T, p string) {
	t.Helper()
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

// markerNames lists the files of the marker folder under the config's state dir.
func markerNames(t *testing.T, cfg config.Config) []string {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(cfg.StateDir, "mashctl-target"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

var sessionEnv = map[string]string{"MASH_SERVER": "tls://env:4222", "MASH_LAUNCH_TOKEN": "t"}

const sessionFile = `{"servers":"tls://file:4222"}`

func TestAnnouncePrintsOncePerSession(t *testing.T) {
	fakeSid(t, 4242)
	cfg, env := loadCfg(t, sessionFile, sessionEnv)
	first := announced(cfg, env)
	if !strings.Contains(first, "overrides config.json's servers") || !strings.Contains(first, "inside a mash session") {
		t.Fatalf("first call:\n%s", first)
	}
	if got := announced(cfg, env); got != "" {
		t.Errorf("second call printed:\n%s", got)
	}
	names := markerNames(t, cfg)
	if len(names) != 1 || names[0] != "4242" {
		t.Fatalf("markers: %v", names)
	}
	body, err := os.ReadFile(filepath.Join(cfg.StateDir, "mashctl-target", "4242"))
	if lines := strings.Split(string(body), "\n"); err != nil || len(lines) != 3 || lines[0] != "boot/1" || len(lines[1]) != 64 || lines[2] != "" {
		t.Errorf("marker body %q %v", body, err)
	}
	dir := filepath.Join(cfg.StateDir, "mashctl-target")
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("folder: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, names[0])); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("marker: %v %v", fi, err)
	}
}

func TestAnnouncePrintsAgainForAnotherSession(t *testing.T) {
	cfg, env := loadCfg(t, sessionFile, sessionEnv)
	fakeSid(t, 1)
	announced(cfg, env)
	fakeSid(t, 2)
	if got := announced(cfg, env); got == "" {
		t.Error("another session printed nothing")
	}
}

func TestAnnouncePrintsAgainWhenAWarnedValueChanges(t *testing.T) {
	fakeSid(t, 7)
	cfg, env := loadCfg(t, sessionFile, sessionEnv)
	announced(cfg, env)
	changed := map[string]string{"MASH_SERVER": "tls://other:4222", "MASH_LAUNCH_TOKEN": "t", "MASH_STATE_DIR": cfg.StateDir}
	cfg2, env2 := loadCfg(t, sessionFile, changed)
	if got := announced(cfg2, env2); !strings.Contains(got, "tls://other:4222") {
		t.Errorf("changed value did not warn:\n%s", got)
	}
	if got := announced(cfg2, env2); got != "" {
		t.Errorf("repeat printed:\n%s", got)
	}
}

// The marker holds only the last text shown, so going back to an earlier value warns again.
func TestAnnouncePrintsAgainOnReturnToAnEarlierValue(t *testing.T) {
	fakeSid(t, 8)
	cfgA, envA := loadCfg(t, sessionFile, sessionEnv)
	if announced(cfgA, envA) == "" {
		t.Fatal("A printed nothing")
	}
	other := map[string]string{"MASH_SERVER": "tls://other:4222", "MASH_LAUNCH_TOKEN": "t", "MASH_STATE_DIR": cfgA.StateDir}
	cfgB, envB := loadCfg(t, sessionFile, other)
	if announced(cfgB, envB) == "" {
		t.Fatal("B printed nothing")
	}
	if got := announced(cfgA, envA); got == "" {
		t.Error("return to A printed nothing")
	}
	if got := announced(cfgA, envA); got != "" {
		t.Errorf("repeat of A printed:\n%s", got)
	}
}

// A session id handed out again (after a reboot, say) has another identity, so a stale marker hides nothing.
func TestAnnouncePrintsAgainForAReusedSessionID(t *testing.T) {
	fakeSid(t, 21)
	cfg, env := loadCfg(t, sessionFile, sessionEnv)
	announced(cfg, env)
	if got := announced(cfg, env); got != "" {
		t.Fatalf("same identity printed:\n%s", got)
	}
	fakeIdentity(t, "boot/2")
	if got := announced(cfg, env); got == "" {
		t.Error("reused sid with another identity printed nothing")
	}
	if got := announced(cfg, env); got != "" {
		t.Errorf("repeat printed:\n%s", got)
	}
	if names := markerNames(t, cfg); len(names) != 1 {
		t.Errorf("markers: %v", names)
	}
}

// A marker folder that is a link is left alone: the warnings print every time, nothing is written, nothing is removed.
func TestAnnounceSymlinkedMarkerFolderIsLeftAlone(t *testing.T) {
	fakeSid(t, 31)
	cfg, env := loadCfg(t, sessionFile, sessionEnv)
	target := t.TempDir()
	victim := filepath.Join(target, "999")
	oldFile(t, victim)
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(cfg.StateDir, "mashctl-target")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if got := announced(cfg, env); got == "" {
			t.Errorf("call %d printed nothing", i)
		}
	}
	if _, err := os.Lstat(victim); err != nil {
		t.Errorf("old file in the link's target removed: %v", err)
	}
	if es, _ := os.ReadDir(target); len(es) != 1 {
		t.Errorf("link target holds %d entries, want 1", len(es))
	}
}

func TestStatStartTimeCountsFromTheLastParen(t *testing.T) {
	stat := "4242 (a b) (c) S 1 4242 4242 34816 4242 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 12345678 900 18446744073709551615 1 1 0 0 0 0 0 0 0 0 0 0 17 3 0 0 0 0 0\n"
	got, err := statStartTime(stat)
	if err != nil || got != "987654" {
		t.Errorf("got %q %v, want 987654", got, err)
	}
	for _, bad := range []string{"", "1 (x S 1", "1 (x) S 1 2"} {
		if got, err := statStartTime(bad); err == nil {
			t.Errorf("statStartTime(%q) = %q, want an error", bad, got)
		}
	}
}

func TestSysSessionIdentityOfThisSession(t *testing.T) {
	if _, err := os.Stat("/proc/sys/kernel/random/boot_id"); err != nil {
		t.Skip("no /proc")
	}
	sid, err := getsid()
	if err != nil {
		t.Skip(err)
	}
	if id := sysSessionIdentity(sid); !strings.Contains(id, "/") || strings.ContainsAny(id, " \n") {
		t.Errorf("identity %q", id)
	}
}

func TestAnnounceDetailAlwaysPrintsAndLeavesNoMarker(t *testing.T) {
	fakeSid(t, 9)
	cfg, env := loadCfg(t, sessionFile, sessionEnv)
	for i := 0; i < 2; i++ {
		if got := announcedDetail(cfg, env); !strings.Contains(got, "overrides config.json's servers") {
			t.Errorf("call %d printed %q", i, got)
		}
	}
	if names := markerNames(t, cfg); len(names) != 0 {
		t.Errorf("markers: %v", names)
	}
	// a marker already there is not read either
	announced(cfg, env)
	if got := announcedDetail(cfg, env); got == "" {
		t.Error("detail honoured a marker")
	}
}

func TestAnnounceUnwritableStateDirPrintsEveryTime(t *testing.T) {
	fakeSid(t, 5)
	cfg, env := loadCfg(t, sessionFile, sessionEnv)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = filepath.Join(blocker, "state") // under a file: cannot be made
	for i := 0; i < 2; i++ {
		if got := announced(cfg, env); got == "" {
			t.Errorf("call %d printed nothing", i)
		}
	}
	cfg.StateDir = ""
	if got := announced(cfg, env); got == "" {
		t.Error("no state dir: printed nothing")
	}
}

func TestAnnounceNoSessionIDPrintsEveryTime(t *testing.T) {
	old := getsid
	getsid = func() (int, error) { return 0, os.ErrInvalid }
	t.Cleanup(func() { getsid = old })
	cfg, env := loadCfg(t, sessionFile, sessionEnv)
	for i := 0; i < 2; i++ {
		if got := announced(cfg, env); got == "" {
			t.Errorf("call %d printed nothing", i)
		}
	}
}

func TestAnnounceRemovesOldMarkersOnly(t *testing.T) {
	fakeSid(t, 11)
	cfg, env := loadCfg(t, sessionFile, sessionEnv)
	dir := filepath.Join(cfg.StateDir, "mashctl-target")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	young := time.Now().Add(-6 * 24 * time.Hour)
	oldFile(t, filepath.Join(dir, "1"))
	oldFile(t, filepath.Join(dir, "old-notes")) // old, but not named by a session id
	oldFile(t, filepath.Join(dir, "tmp-5"))
	p := filepath.Join(dir, "2")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, young, young); err != nil {
		t.Fatal(err)
	}
	// a folder is never removed, even one named by digits
	if err := os.Mkdir(filepath.Join(dir, "3"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "3"), old, old); err != nil {
		t.Fatal(err)
	}
	announced(cfg, env)
	got := map[string]bool{}
	for _, n := range markerNames(t, cfg) {
		got[n] = true
	}
	if got["1"] {
		t.Error("old all-digit marker kept")
	}
	for _, keep := range []string{"2", "3", "11", "old-notes", "tmp-5"} {
		if !got[keep] {
			t.Errorf("%s removed: %v", keep, got)
		}
	}
	if len(got) != 5 {
		t.Errorf("entries: %v", got)
	}
}

func TestAnnounceMarkerHoldsNoSecret(t *testing.T) {
	fakeSid(t, 13)
	cfg, env := loadCfg(t, `{"servers":"tls://u:filepass@file:4222"}`, map[string]string{"MASH_SERVER": "tls://bob:hunter2@h:4222", "MASH_LAUNCH_TOKEN": "tok-secret"})
	announced(cfg, env)
	for _, n := range markerNames(t, cfg) {
		body, err := os.ReadFile(filepath.Join(cfg.StateDir, "mashctl-target", n))
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"hunter2", "filepass", "tok-secret", "bob", "tls://"} {
			if strings.Contains(n, bad) || strings.Contains(string(body), bad) {
				t.Errorf("marker %q holds %q", n, bad)
			}
		}
	}
}

// The specification's output holds no target line, with or without --detail: with nothing overridden, nothing prints.
func TestAnnounceSaysNothingWhenNothingIsOverridden(t *testing.T) {
	cfg, env := loadCfg(t, `{"endpoint":"fileowner.dev.x","admin_creds":"/f/admin.creds"}`,
		map[string]string{"MASH_SERVER": "tls://scratch:4222"})
	if got := announced(cfg, env); got != "" {
		t.Fatalf("got %q, want nothing", got)
	}
}

func TestAnnounceEnvOverFileWarnsWithBothValues(t *testing.T) {
	cfg, env := loadCfg(t, `{"servers":"tls://file:4222","endpoint":"fo.dev.x","admin_creds":"/f/a.creds","ca":"/f/ca.pem"}`,
		map[string]string{"MASH_SERVER": "tls://env:4222", "MASH_ENDPOINT": "eo.dev.x", "MASH_ADMIN_CREDS": "/e/a.creds", "MASH_CA": "/e/ca.pem", "MASH_LAUNCH_TOKEN": "x"})
	got := announced(cfg, env)
	for _, w := range []string{
		"warning: MASH_SERVER (tls://env:4222) overrides config.json's servers (tls://file:4222); mashctl is acting on tls://env:4222.",
		"warning: MASH_ENDPOINT (eo.dev.x) overrides config.json's endpoint (fo.dev.x)",
		"warning: MASH_ADMIN_CREDS (/e/a.creds) overrides config.json's admin_creds (/f/a.creds)",
		"warning: MASH_CA (/e/ca.pem) overrides config.json's ca (/f/ca.pem)",
		"unset them to use config.json.",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("lacks %q:\n%s", w, got)
		}
	}
}

// A central host sets no launch token and no MASH_ENDPOINT: its MASH_SERVER over config.json is meant, and the warning
// about the endpoint session does not apply.
func TestAnnounceEnvOverFileNoWarningWithoutALaunchToken(t *testing.T) {
	cfg, env := loadCfg(t, `{"servers":"tls://file:4222","endpoint":"fo.dev.x"}`,
		map[string]string{"MASH_SERVER": "tls://a:4222,tls://b:4222"})
	got := announced(cfg, env)
	if strings.Contains(got, "endpoint session") {
		t.Errorf("warned on a central host:\n%s", got)
	}
}

func TestAnnounceAgreeingOrNoFileNoWarning(t *testing.T) {
	cfg, env := loadCfg(t, `{"servers":"tls://same:4222","endpoint":"o.dev.x"}`, map[string]string{"MASH_SERVER": "tls://same:4222", "MASH_ENDPOINT": "o.dev.x"})
	if got := announced(cfg, env); got != "" {
		t.Errorf("agreeing values warned:\n%s", got)
	}
	cfg, env = loadCfg(t, "", map[string]string{"MASH_SERVER": "tls://e:4222", "MASH_ENDPOINT": "o.dev.x"})
	if got := announced(cfg, env); got != "" {
		t.Errorf("no file:\n%s", got)
	}
	// A value only in the file is not an override.
	cfg, env = loadCfg(t, `{"servers":"tls://file:4222","endpoint":"o.dev.x"}`, nil)
	if got := announced(cfg, env); got != "" {
		t.Errorf("file only:\n%s", got)
	}
}

func TestAnnounceSessionVariablesAddTheWarning(t *testing.T) {
	for _, v := range []string{"MASH_LAUNCH_TOKEN"} {
		cfg, env := loadCfg(t, "", map[string]string{"MASH_SERVER": "tls://session:4222", "MASH_ENDPOINT": "o.dev.x", v: "x"})
		got := announced(cfg, env)
		if !strings.Contains(got, "inside a mash session, and tls://session:4222 (MASH_SERVER) is that session's own server") {
			t.Errorf("%s: no session warning:\n%s", v, got)
		}
	}
	// The session variables alone, with the url from config.json, add nothing.
	cfg, env := loadCfg(t, `{"servers":"tls://file:4222","endpoint":"o.dev.x"}`, map[string]string{"MASH_ENDPOINT": "o.dev.x"})
	if got := announced(cfg, env); strings.Contains(got, "warning") {
		t.Errorf("url from the file:\n%s", got)
	}
}

// MASH_ENDPOINT (from the environment or the --endpoint flag) is not a sign of a mash session: only the launch token is.
// The session warning fires on a launch token, and when MASH_ENDPOINT comes from the environment while config.json
// names servers; it stays quiet for a central host (no token, no endpoint in the environment, or none in config.json).
func TestAnnounceSessionWarningKeysOnTheLaunchTokenOrAnEnvEndpointOverAFileWithServers(t *testing.T) {
	const file = `{"servers":"tls://file:4222","endpoint":"fo.dev.x"}`
	warned := func(got string) bool {
		return strings.Contains(got, "inside a mash session") || strings.Contains(got, "belong to the endpoint session")
	}
	for name, c := range map[string]struct {
		file string
		env  map[string]string
		want bool
	}{
		"endpoint env, servers in file":    {file, map[string]string{"MASH_ENDPOINT": "eo.dev.x"}, true},
		"endpoint env and server env":      {file, map[string]string{"MASH_ENDPOINT": "eo.dev.x", "MASH_SERVER": "tls://env:4222"}, true},
		"launch token":                     {file, map[string]string{"MASH_LAUNCH_TOKEN": "t", "MASH_SERVER": "tls://env:4222"}, true},
		"endpoint env, no servers in file": {`{"endpoint":"fo.dev.x"}`, map[string]string{"MASH_ENDPOINT": "eo.dev.x", "MASH_SERVER": "tls://env:4222"}, false},
		"central host: server env only":    {file, map[string]string{"MASH_SERVER": "tls://env:4222"}, false},
		"endpoint only in file, no env":    {file, map[string]string{}, false},
	} {
		cfg, getenv := loadCfg(t, c.file, c.env)
		if got := announced(cfg, getenv); warned(got) != c.want {
			t.Errorf("%s: warned=%v, want %v:\n%s", name, warned(got), c.want, got)
		}
	}
}

func TestAnnounceMasksURLPasswordAndNeverPrintsCreds(t *testing.T) {
	dir := t.TempDir()
	creds := filepath.Join(dir, "admin.creds")
	secret := "SUAABCDEFSECRETSEEDVALUE"
	if err := os.WriteFile(creds, []byte("-----BEGIN NATS USER JWT-----\neyJhbGciOi\n------END NATS USER JWT-----\n"+secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, env := loadCfg(t, `{"servers":"tls://u:filepass@file:4222"}`, map[string]string{"MASH_SERVER": "tls://bob:hunter2@h:4222,tls://h2:4222", "MASH_ENDPOINT": "o.dev.n", "MASH_ADMIN_CREDS": creds, "MASH_LAUNCH_TOKEN": "t"})
	got := announced(cfg, env)
	for _, bad := range []string{"hunter2", "filepass", secret, "eyJ", "BEGIN"} {
		if strings.Contains(got, bad) {
			t.Errorf("printed %q:\n%s", bad, got)
		}
	}
	if !strings.Contains(got, "tls://***@h:4222,tls://h2:4222") || !strings.Contains(got, "(tls://***@file:4222)") {
		t.Errorf("url not masked as expected:\n%s", got)
	}
}

// The verbs, in process against a real server.

func TestNoTargetLineEvenWithDetail(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_LAUNCH_TOKEN"] = "sessionagent"

	out, errb, code := h.run("limits", "show")
	if code != 0 || strings.Contains(errb, "target server") || !strings.Contains(out, "inbox size:") {
		t.Errorf("limits show: %d %q", code, errb)
	}
	// the specification's output of a verb holds no target line, with --detail or without; the session warning stays
	for _, args := range [][]string{{"limits", "apply"}, {"--detail", "limits", "apply"}, {"endpoint", "delete", "o.g.zz", "--yes"}, {"endpoint", "delete", "o.g.zz", "--yes", "--detail"}} {
		h.env["MASH_STATE_DIR"] = t.TempDir() // a fresh session each time: the warning is given once per session
		_, errb, _ := h.run(args...)
		errb = unfold(errb)
		if strings.Contains(errb, "target server") {
			t.Errorf("%v: a target line: %q", args, errb)
		}
		if !strings.Contains(errb, "inside a mash session") {
			t.Errorf("%v: no session warning in %q", args, errb)
		}
	}
}

func TestTargetWarnsWhenEnvOverridesConfigJSON(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_LAUNCH_TOKEN"] = "sessionagent" // the warning is given inside an endpoint session only
	if err := os.WriteFile(filepath.Join(h.dir, "config.json"), []byte(`{"servers":"tls://scratch.example:4222"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, errb, code := h.run("limits", "apply")
	if code != 0 {
		t.Fatalf("limits: %d %q", code, errb)
	}
	errb = unfold(errb)
	want := "warning: MASH_SERVER (" + h.e.URL + ") overrides config.json's servers (tls://scratch.example:4222); mashctl is acting on " + h.e.URL + "."
	if !strings.Contains(errb, want) || strings.Contains(errb, "overrides config.json's endpoint") {
		t.Errorf("stderr:\n%s\nwant %q", errb, want)
	}
	// With the file and the environment agreeing there is no warning.
	delete(h.env, "MASH_LAUNCH_TOKEN")
	if err := os.WriteFile(filepath.Join(h.dir, "config.json"), []byte(`{"servers":"`+h.e.URL+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errb, _ := h.run("limits", "apply"); strings.Contains(errb, "warning") {
		t.Errorf("agreeing: %q", errb)
	}
}

// A password (or user name) with the letter s in it is masked like any other: the character classes of the pattern
// exclude whitespace, not the letter s (codex on #208).
func TestMaskURLHidesPasswordsWithTheLetterS(t *testing.T) {
	for in, want := range map[string]string{
		"tls://sam:secret@host":                "tls://***@host",
		"tls://sam:secret@host:4222":           "tls://***@host:4222",
		"nats://a:b@h1:4222,tls://sam:ssss@h2": "nats://***@h2",
		"tls://h:4222":                         "tls://h:4222",
		"tls://user@h:4222":                    "tls://***@h:4222",
	} {
		if got := maskURL(in); got != want {
			t.Errorf("maskURL(%q) = %q, want %q", in, got, want)
		}
	}
}
