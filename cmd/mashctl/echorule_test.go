package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeWords are words that are never printed. All fake; each holds FAKE.
var fakeWords = []string{
	"user:FAKE-not-a-real-password@host:4222",
	"eyJFAKEnotarealtoken",
	"SUAFAKESEEDAAAAAAAAAAAAAAAAAAAAAA",
	"FAKE" + strings.Repeat("a", 50),
}

// wantHidden runs args, in text and with --json, and wants no fake word in the answer.
func wantHidden(t *testing.T, env map[string]string, args ...string) {
	t.Helper()
	for _, a := range [][]string{args, append(slices.Clone(args), "--json")} {
		d := t.TempDir()
		e := map[string]string{"HOME": d, "MASH_CONFIG_DIR": d}
		for k, v := range env {
			e[k] = v
		}
		var out, errb bytes.Buffer
		runEnv(a, func(k string) string { return e[k] }, &out, &errb)
		if got := out.String() + errb.String(); strings.Contains(strings.ToUpper(got), "FAKE") {
			t.Errorf("%v %v: value printed: %q", env, a, got)
		}
	}
}

// An unknown flag's name goes through the rule too.
func TestMashctlFlagNameNeverPrintsASecret(t *testing.T) {
	names := []string{"--user:FAKE-pa=ssword@host"}
	for _, w := range fakeWords {
		names = append(names, "--"+w, "-"+w)
	}
	for _, f := range names {
		for _, v := range []string{"", "status", "limits", "limits show", "version", "doctor", "init", "endpoint", "endpoint list", "endpoint show alice.dev.design"} {
			wantHidden(t, nil, append(strings.Fields(v), f)...)
		}
	}
	d := t.TempDir()
	var out, errb bytes.Buffer
	runEnv([]string{"status", "--user:FAKE-x@host", "--json"}, func(k string) string { return map[string]string{"HOME": d}[k] }, &out, &errb)
	if want := `{"error":"unknown flag","hint":"mashctl status --help"}` + "\n"; out.String() != want {
		t.Errorf("json: %q %q", &out, &errb)
	}
}

// Words elsewhere: a flag taken for a value, addresses, config.json, a key pasted as a server address or a file name.
func TestMashctlSettingsNeverPrintASecret(t *testing.T) {
	for _, w := range fakeWords {
		wantHidden(t, nil, "status", "--creds", "--"+w)
		wantHidden(t, nil, "endpoint", "create", "alice.dev.design", "--out", "--"+w)
		wantHidden(t, nil, "endpoint", "show", w)
		wantHidden(t, map[string]string{"MASH_ENDPOINT": w}, "doctor")
		d := t.TempDir()
		b, err := json.Marshal(map[string]string{"endpoint": w})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "config.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, v := range [][]string{{"status"}, {"doctor"}, {"limits", "show"}} {
			wantHidden(t, map[string]string{"MASH_CONFIG_DIR": d}, v...)
		}
	}
	for _, w := range []string{"eyJFAKEnotarealtoken", "SUAFAKESEEDAAAAAAAAAAAAAAAAAAAAAA"} {
		for _, s := range []string{w, "tls://" + w, "bogus://" + w} {
			for _, v := range [][]string{{"status"}, {"doctor"}, {"endpoint", "list"}} {
				wantHidden(t, nil, append(slices.Clone(v), "--server", s)...)
			}
		}
		wantHidden(t, nil, "init", "--config", w)
	}
}

// A key pasted where a key name or a file path belongs is not printed back.
func TestMashctlKeyNameAndPathNeverPrintAKey(t *testing.T) {
	for _, w := range []string{"eyJFAKEnotarealtoken", "SUAFAKESEEDAAAAAAAAAAAAAAAAAAAAAA"} {
		wantHidden(t, nil, "endpoint", "unset", "alice.dev.design", w)
		wantHidden(t, nil, "endpoint", "set", "alice.dev.design", w+"=x")
		p := filepath.Join(t.TempDir(), w)
		for _, args := range [][]string{{"init", "--config", p}, {"limits", "apply", "--creds", p}, {"status", "--creds", p}, {"endpoint", "create", "alice.dev.design", "--ca", p}} {
			wantHidden(t, map[string]string{"MASH_SERVER": "tls://127.0.0.1:1"}, args...)
		}
	}
}
