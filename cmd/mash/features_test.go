package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/config"
)

func TestServeFeatureFlagForms(t *testing.T) {
	env, lookup := wakeEnv(map[string]string{"MASH_FEATURES": "other", "OTHER": "keep"})
	for _, args := range [][]string{
		{"serve", "--feature", "events"},
		{"serve", "--feature=events"},
		{"serve", "--accept-unverified", "--feature", "events", "--wake-count", "3"},
	} {
		rest, _, l, err := serveFlags(args, env, lookup)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		for _, a := range rest {
			if strings.HasPrefix(a, "--feature") || a == "events" {
				t.Fatalf("%v: the flag stays in %v", args, rest)
			}
		}
		if v, ok := l(config.FeatureFlagKey); !ok || v != "events" {
			t.Fatalf("%v: lookup %q %v", args, v, ok)
		}
		if v, _ := l("OTHER"); v != "keep" {
			t.Fatal("other keys pass through")
		}
	}
}

func TestServeFeatureFlagRepeats(t *testing.T) {
	env, lookup := wakeEnv(nil)
	_, _, l, err := serveFlags([]string{"serve", "--feature", "events", "--feature=foo"}, env, lookup)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(l, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Features.Has("events") || !reflect.DeepEqual(cfg.Features.Unknown, []string{"foo"}) {
		t.Fatalf("%+v", cfg.Features)
	}
	// other commands do not take it
	rest, _, _, _ := serveFlags([]string{"inbox", "--feature", "events"}, env, lookup)
	if len(rest) != 3 {
		t.Fatalf("%v", rest)
	}
}

func TestServeFeatureFlagMissingValueIsAUsageError(t *testing.T) {
	env, lookup := wakeEnv(nil)
	_, _, _, err := serveFlags([]string{"serve", "--feature"}, env, lookup)
	if err == nil || !strings.Contains(err.Error(), "--feature needs a feature name") {
		t.Fatalf("%v", err)
	}
	r := runMash(map[string]string{"HOME": t.TempDir()}, "serve", "--feature")
	if r.code != 2 || !strings.Contains(r.errs, "--feature needs a feature name") || !strings.Contains(r.errs, "mash serve --help") {
		t.Fatalf("%d %q", r.code, r.errs)
	}
}

func TestServeFeatureFlagBadValuesAreUsageErrors(t *testing.T) {
	env, lookup := wakeEnv(nil)
	for _, args := range [][]string{
		{"serve", "--feature", "--accept-unverified"},
		{"serve", "--feature", "-x"},
	} {
		_, _, _, err := serveFlags(args, env, lookup)
		if err == nil || !strings.Contains(err.Error(), "--feature needs a feature name") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	// A blank value counts as not set (ADR 0214): no usage error, and no feature is taken from the flag.
	for _, args := range [][]string{{"serve", "--feature="}, {"serve", "--feature", ""}, {"serve", "--feature", " "}, {"serve", "--feature= "}} {
		_, _, l, err := serveFlags(args, env, lookup)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if v, ok := l(config.FeatureFlagKey); ok && v != "" {
			t.Fatalf("%v: the flag set %q", args, v)
		}
	}
	// The = form names its value outright: it reaches the resolver, which warns about an unknown name and drops it.
	if _, _, _, err := serveFlags([]string{"serve", "--feature=-x"}, env, lookup); err != nil {
		t.Fatalf("--feature=-x: %v", err)
	}
	r := runMash(map[string]string{"HOME": t.TempDir()}, "serve", "--feature", "--accept-unverified")
	if r.code != 2 || !strings.Contains(r.errs, "--feature needs a feature name") {
		t.Fatalf("%d %q", r.code, r.errs)
	}
}

func TestVersionAndStatusWarnAboutFeaturesOnlyAfterTheirArgumentsAreAccepted(t *testing.T) {
	for _, cmd := range []string{"version", "status"} {
		for _, args := range [][]string{{cmd, "--bogus"}, {cmd, "--bogus", "--json"}} {
			r := runMash(featureEnv(t, map[string]string{"MASH_FEATURES": "foo,events"}), args...)
			if r.code != 2 || strings.Contains(r.errs, "unknown feature") {
				t.Fatalf("%v: %d %q", args, r.code, r.errs)
			}
		}
	}
}

func featureEnv(t *testing.T, extra map[string]string) map[string]string {
	t.Helper()
	d := t.TempDir()
	env := map[string]string{"HOME": d, "MASH_CONFIG_DIR": d, "MASH_ENDPOINT": "env.dev.fromenv", "MASH_SERVER": "tls://x:4222"}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func TestStatusListsFeatures(t *testing.T) {
	r := runMash(featureEnv(t, nil), "status")
	if strings.Contains(r.out, "features") || strings.Contains(r.errs, "warning") {
		t.Fatalf("nothing extra when none is on: %q %q", r.out, r.errs)
	}
	r = runMash(featureEnv(t, map[string]string{"MASH_FEATURES": "events"}), "status")
	if !strings.HasSuffix(r.out, "\nfeatures: events (MASH_FEATURES)\n") {
		t.Fatalf("%q", r.out)
	}
	r = runMash(featureEnv(t, map[string]string{"MASH_FEATURES": "events"}), "status", "--json")
	var got struct {
		Features []map[string]string `json:"features"`
	}
	if err := json.Unmarshal([]byte(r.out), &got); err != nil || !reflect.DeepEqual(got.Features, []map[string]string{{"name": "events", "source": "MASH_FEATURES"}}) {
		t.Fatalf("%q %v", r.out, err)
	}
	r = runMash(featureEnv(t, nil), "status", "--json")
	if !strings.Contains(r.out, `"features":[]`) {
		t.Fatalf("always present: %q", r.out)
	}
	r = runMash(featureEnv(t, nil), "status", "--json", "--detail")
	if !strings.Contains(r.out, `"features":[]`) {
		t.Fatalf("also in the detail: %q", r.out)
	}
}

func TestStatusUnknownFeatureWarnsOnStderrOnly(t *testing.T) {
	r := runMash(featureEnv(t, map[string]string{"MASH_FEATURES": "foo,events"}), "status", "--json")
	if strings.Count(r.errs, `warning: unknown feature "foo"; known: events`) != 1 {
		t.Fatalf("stderr %q", r.errs)
	}
	if strings.Contains(r.out, "warning") || strings.Contains(r.out, "foo") {
		t.Fatalf("stdout %q", r.out)
	}
}

func TestVersionListsFeatures(t *testing.T) {
	env := featureEnv(t, nil)
	r := runMash(env, "version")
	if r.code != 0 || strings.Contains(r.out, "features") || strings.Count(r.out, "\n") != 1 {
		t.Fatalf("%d %q", r.code, r.out)
	}
	env["MASH_FEATURES"] = "events,foo"
	r = runMash(env, "version")
	if r.code != 0 || !strings.HasSuffix(r.out, "\nfeatures: events (MASH_FEATURES)\n") {
		t.Fatalf("%d %q", r.code, r.out)
	}
	if strings.Count(r.errs, `warning: unknown feature "foo"; known: events`) != 1 {
		t.Fatalf("stderr %q", r.errs)
	}
	r = runMash(env, "version", "--json")
	var v struct {
		Features []map[string]string `json:"features"`
	}
	if err := json.Unmarshal([]byte(r.out), &v); err != nil || len(v.Features) != 1 || v.Features[0]["name"] != "events" || v.Features[0]["source"] != "MASH_FEATURES" {
		t.Fatalf("%q %v", r.out, err)
	}
	if strings.Contains(r.out, "warning") {
		t.Fatalf("no warning in stdout: %q", r.out)
	}
	delete(env, "MASH_FEATURES")
	r = runMash(env, "version", "--json")
	if !strings.Contains(r.out, `"features":[]`) {
		t.Fatalf("always present: %q", r.out)
	}
}

func TestVersionSurvivesABrokenConfig(t *testing.T) {
	clean := runMash(featureEnv(t, nil), "version")
	for _, body := range []string{`{not json`, `{"features":"events"}`, `{"features":["events"],"wake_count":"x","settle_ms":"y"}`} {
		env := featureEnv(t, map[string]string{"MASH_FEATURES": "events"})
		if err := os.WriteFile(filepath.Join(env["MASH_CONFIG_DIR"], "config.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		r := runMash(env, "version")
		if r.code != 0 || r.out != clean.out || r.errs != "" {
			t.Errorf("%s: %d %q %q; want %q", body, r.code, r.out, r.errs, clean.out)
		}
		j := runMash(env, "version", "--json")
		if j.code != 0 || !strings.Contains(j.out, `"features":[]`) {
			t.Errorf("%s: %d %q", body, j.code, j.out)
		}
	}
}

func TestFeaturesFromConfigFileAreListed(t *testing.T) {
	env := featureEnv(t, nil)
	if err := os.WriteFile(filepath.Join(env["MASH_CONFIG_DIR"], "config.json"), []byte(`{"features":["events"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := runMash(env, "version"); !strings.HasSuffix(r.out, "\nfeatures: events (config.json)\n") {
		t.Fatalf("%q", r.out)
	}
}

func TestServeHelpListsTheFeatureFlag(t *testing.T) {
	r := runMash(map[string]string{"HOME": t.TempDir()}, "serve", "--help")
	flat := strings.Join(strings.Fields(r.out), " ")
	want := `--feature <name> Turn on an experimental feature (repeatable). Known: events. Experimental: it may change or go away. Also MASH_FEATURES (comma list) and the config key "features".`
	if !strings.Contains(flat, want) {
		t.Fatalf("%q", r.out)
	}
}

func TestServeBlankFeatureIsDroppedNotUnknown(t *testing.T) {
	env, lookup := wakeEnv(nil)
	for _, args := range [][]string{{"serve", "--feature="}, {"serve", "--feature", ""}, {"serve", "--feature= "}} {
		rest, _, _, err := serveFlags(args, env, lookup)
		if err != nil || !reflect.DeepEqual(rest, []string{"serve"}) {
			t.Fatalf("%q: %v %v", args, rest, err)
		}
	}
	for _, a := range []string{"--feature=", "--feature="} {
		r := runMash(map[string]string{"HOME": t.TempDir()}, "serve", a)
		if strings.Contains(r.errs, "unknown") || strings.Contains(r.errs, "flag") {
			t.Fatalf("%s: %d %q", a, r.code, r.errs)
		}
	}
}
