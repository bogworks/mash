package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeWords are words that are never printed: a password, a token, a seed, an over-long one. All fake; each holds FAKE.
var fakeWords = []string{
	"user:FAKE-not-a-real-password@host:4222",
	"eyJFAKEnotarealtoken",
	"SUAFAKESEEDAAAAAAAAAAAAAAAAAAAAAA",
	"FAKE" + strings.Repeat("a", 50),
}

func wantHidden(t *testing.T, env map[string]string, args ...string) {
	t.Helper()
	e := map[string]string{"HOME": t.TempDir()}
	for k, v := range env {
		e[k] = v
	}
	out, errs, _ := statusOut(t, e, args...)
	if strings.Contains(strings.ToUpper(out+errs), "FAKE") {
		t.Errorf("%v %v: value printed: stdout %q, stderr %q", env, args, out, errs)
	}
}

func configDirWith(t *testing.T, key, value string) string {
	t.Helper()
	d := t.TempDir()
	b, err := json.Marshal(map[string]string{key: value})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "config.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return d
}

// Every bad endpoint names where it was given, and is shown only as the echo rule allows.
func TestMashBadEndpoint(t *testing.T) {
	run := func(env map[string]string, args ...string) string {
		env["HOME"] = t.TempDir()
		out, errs, _ := statusOut(t, env, args...)
		return out + errs
	}
	for _, verb := range []string{"inbox", "who", "status", "doctor"} {
		if got := run(map[string]string{}, verb, "--endpoint", "bob"); !strings.Contains(got, "--endpoint: ") || strings.Contains(got, "MASH_ENDPOINT:") {
			t.Errorf("%s --endpoint bob: %q", verb, got)
		}
		if got := run(map[string]string{"MASH_ENDPOINT": "bob"}, verb); !strings.Contains(got, "MASH_ENDPOINT: ") {
			t.Errorf("MASH_ENDPOINT=bob %s: %q", verb, got)
		}
		for _, w := range fakeWords {
			wantHidden(t, nil, verb, "--endpoint", w)
			wantHidden(t, nil, verb, "--json", "--endpoint", w)
			wantHidden(t, map[string]string{"MASH_ENDPOINT": w}, verb)
			wantHidden(t, map[string]string{"MASH_CONFIG_DIR": configDirWith(t, "endpoint", w)}, verb)
		}
	}
}

// An unknown flag's name goes through the rule too, in text and with --json.
func TestMashFlagNameNeverPrintsASecret(t *testing.T) {
	names := []string{"--user:FAKE-pa=ssword@host"}
	for _, w := range fakeWords {
		names = append(names, "--"+w, "-"+w)
	}
	for _, f := range names {
		for _, args := range [][]string{{f}, {"status", f}, {"send", f}, {"key", f}, {"key", "create", f}, {"help", f}, {"serve", f}, {"version", f}} {
			wantHidden(t, nil, args...)
			if args[0] != "serve" {
				wantHidden(t, nil, append([]string{"--json"}, args...)...)
			}
		}
	}
	wantMashUsage(t, []string{"--user:FAKE-not-a-real-password@host"}, "unknown flag", "mash --help")
	wantMashUsage(t, []string{"status", "--user:FAKE-not-a-real-password@host"}, "unknown flag", "mash status --help")
}

// Words elsewhere: a flag taken for a value, settings, config.json, a key pasted as a server address.
func TestMashSettingsNeverPrintASecret(t *testing.T) {
	const ep, srv = "alice.dev.design", "tls://127.0.0.1:1"
	for _, w := range fakeWords {
		wantHidden(t, nil, "status", "--creds", "--"+w)
		wantHidden(t, map[string]string{"MASH_ENDPOINT": ep, "MASH_SERVER": srv}, "who", "--label", w+"=")
		for _, v := range []string{"MASH_SETTLE_MS", "MASH_BATCH_MSGS", "MASH_SPOOL_FROM_START", "MASH_SPOOL_REQUIRED", "MASH_ACCEPT_UNVERIFIED", "MASH_IDLE_WAKE", "MASH_RELAY_WINDOW", "MASH_OPEN_TIMEOUT", "MASH_NAME_RULE_REQUIRED", "MASH_WAKE_COUNT", "MASH_WAKE_AGE", "MASH_HOST", "MASH_FEATURES"} {
			for _, verb := range []string{"status", "doctor", "serve", "hook"} {
				wantHidden(t, map[string]string{"MASH_ENDPOINT": ep, "MASH_SERVER": srv, v: w}, verb)
			}
		}
		for _, k := range []string{"idle_wake", "relay_window", "open_timeout", "wake_count", "wake_age", "host"} {
			d := configDirWith(t, k, w)
			for _, verb := range []string{"status", "serve", "hook"} {
				wantHidden(t, map[string]string{"MASH_CONFIG_DIR": d, "MASH_ENDPOINT": ep, "MASH_SERVER": srv}, verb)
			}
		}
	}
	for _, w := range []string{"eyJFAKEnotarealtoken", "SUAFAKESEEDAAAAAAAAAAAAAAAAAAAAAA"} {
		for _, s := range []string{w, "tls://" + w, "nats://" + w + ":4222", "bogus://" + w} {
			for _, verb := range []string{"status", "doctor", "who", "inbox"} {
				wantHidden(t, map[string]string{"MASH_ENDPOINT": ep}, verb, "--server", s)
			}
		}
	}
}

// The hint of an error found before the verb ran names the sub-verb past global options.
func TestMashKeyHintPastGlobalOptions(t *testing.T) {
	for in, want := range map[string]string{
		"key --json create --creds":          "mash key create --help",
		"key --server x create --creds":      "mash key create --help",
		"key --detail --ca=x create":         "mash key create --help",
		"key --server create --creds":        "mash key --help",
		"--json key --no-color --config-dir": "mash key --help",
	} {
		if got := verbHint(strings.Fields(in)); got != want {
			t.Errorf("verbHint(%s) = %q, want %q", in, got, want)
		}
	}
	wantMashUsage(t, []string{"key", "--detail", "create", "--creds"}, "--creds needs a value", "mash key create --help")
}

// A key pasted where a file path belongs is not printed back; a long path still is.
func TestMashPathNeverPrintsAKey(t *testing.T) {
	const ep, srv = "alice.dev.design", "tls://127.0.0.1:1"
	env := map[string]string{"MASH_ENDPOINT": ep, "MASH_SERVER": srv}
	for _, w := range []string{"eyJFAKEnotarealtoken", "SUAFAKESEEDAAAAAAAAAAAAAAAAAAAAAA"} {
		d := t.TempDir()
		there := filepath.Join(d, w)
		if err := os.WriteFile(there, []byte("not a creds file"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{w, there, filepath.Join(d, "none", w)} {
			for _, args := range [][]string{{"join", p}, {"send", "bob.dev.design", "--file", p}, {"status", "--creds", p}, {"doctor", "--creds", p}, {"inbox", "--creds", p}} {
				wantHidden(t, env, args...)
				wantHidden(t, env, append([]string{"--json"}, args...)...)
			}
		}
		wantHidden(t, env, "key", "create", "--out", there)
		// A key pair written under such a name is not named either.
		wantHidden(t, env, "key", "create", "--out", filepath.Join(t.TempDir(), w))
		wantHidden(t, env, "--json", "key", "create", "--out", filepath.Join(t.TempDir(), w))
	}
	long := filepath.Join(t.TempDir(), strings.Repeat("long-folder-name/", 4)+"team.join")
	if out, errs, _ := statusOut(t, map[string]string{"HOME": t.TempDir()}, "join", long); !strings.Contains(out+errs, "team.join") {
		t.Errorf("a long path is not named: %q %q", out, errs)
	}
}
