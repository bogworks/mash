package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const now = "2026-10-31T12:00:00Z"

// rel is one release object of gh api repos/R/releases; published is "" for a draft.
func rel(tag string, draft, pre bool, created, published string) string {
	pub := "null"
	if published != "" {
		pub = `"` + published + `"`
	}
	return `{"tag_name":"` + tag + `","draft":` + boolJSON(draft) + `,"prerelease":` + boolJSON(pre) + `,"created_at":"` + created + `","published_at":` + pub + `}`
}

// withAsset adds one asset (created, updated) to a rel() release.
func withAsset(r, created, updated string) string {
	return strings.TrimSuffix(r, "}") + `,"assets":[{"created_at":"` + created + `","updated_at":"` + updated + `"}]}`
}

func boolJSON(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func tagsJSON(tags ...string) string {
	var refs []string
	for _, t := range tags {
		refs = append(refs, `{"ref":"refs/tags/`+t+`"}`)
	}
	return "[[" + strings.Join(refs, ",") + "]]"
}

func relsJSON(rs ...string) string { return "[[" + strings.Join(rs, ",") + "]]" }

// A tag recorded in the skipped file with a reason needs no release, and must not have a published one; a line with no
// reason records nothing.
func TestRunSkippedTags(t *testing.T) {
	published := rel("v0.6.3", false, false, "2026-10-01T00:00:00Z", "2026-10-01T00:10:00Z")
	const listed = "# never published\nv0.6.3 its changes ship in v0.6.4\n"
	for name, tc := range map[string]struct {
		skipped, rels string
		want          int
		out           string
	}{
		"listed, no release":          {listed, relsJSON(), 0, ""},
		"listed, young draft":         {listed, relsJSON(rel("v0.6.3", true, false, "2026-10-31T11:30:00Z", "")), 0, ""},
		"listed, old draft is R3":     {listed, relsJSON(rel("v0.6.3", true, false, "2026-10-31T09:00:00Z", "")), 1, "R3 o/r v0.6.3: draft release last touched 2026-10-31T09:00:00Z, 3h0m0s old (limit 2h0m0s)\n"},
		"listed, published release":   {listed, relsJSON(published), 1, "R1 o/r v0.6.3: listed in SKIPPED as never published, but has a published release\n"},
		"no reason, no release":       {"v0.6.3\n", relsJSON(), 1, "R1 o/r v0.6.3: tag has no release\n"},
		"no reason, published":        {"v0.6.3\n", relsJSON(published), 0, ""},
		"another tag is not exempted": {"v0.6.2 reason\n", relsJSON(), 1, "R1 o/r v0.6.3: tag has no release\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			tf, rf, sf := filepath.Join(dir, "tags.json"), filepath.Join(dir, "releases.json"), filepath.Join(dir, "skipped.txt")
			for path, body := range map[string]string{tf: tagsJSON("v0.6.3"), rf: tc.rels, sf: tc.skipped} {
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out, errb bytes.Buffer
			got := run([]string{"-repo", "o/r", "-tags", tf, "-releases", rf, "-skipped", sf, "-now", now}, &out, &errb)
			tc.out = strings.ReplaceAll(tc.out, "SKIPPED", sf)
			if got != tc.want || out.String() != tc.out {
				t.Errorf("exit %d stdout %q, want %d %q (stderr %q)", got, out.String(), tc.want, tc.out, errb.String())
			}
		})
	}
}

// A published release of a skipped tag is a violation after its tag is deleted, listed in version order among the other
// R1 lines; a live one is reported once.
func TestRunSkippedDeletedTag(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll("docs", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skippedFile, []byte("v0.6.3 never published\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rels := relsJSON(rel("v0.6.3", false, false, "2026-10-01T00:00:00Z", "2026-10-01T00:10:00Z"))
	const skippedLine = "R1 o/r v0.6.3: listed in docs/skipped-releases.txt as never published, but has a published release\n"
	for name, tc := range map[string]struct{ tags, out string }{
		"no tags":  {tagsJSON(), skippedLine},
		"live tag": {tagsJSON("v0.6.3"), skippedLine},
		"between other tags": {tagsJSON("v0.6.4", "v0.6.2"),
			"R1 o/r v0.6.2: tag has no release\n" + skippedLine + "R1 o/r v0.6.4: tag has no release\n"},
	} {
		t.Run(name, func(t *testing.T) {
			for path, body := range map[string]string{"tags.json": tc.tags, "releases.json": rels} {
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out, errb bytes.Buffer
			got := run([]string{"-repo", "o/r", "-tags", "tags.json", "-releases", "releases.json", "-now", now}, &out, &errb)
			if got != 1 || out.String() != tc.out {
				t.Errorf("exit %d stdout %q, want 1 %q (stderr %q)", got, out.String(), tc.out, errb.String())
			}
		})
	}
}

// The default file is read from the working directory; absent, it records nothing. An unreadable one is exit 2.
func TestRunSkippedFile(t *testing.T) {
	dir := t.TempDir()
	tf, rf := filepath.Join(dir, "tags.json"), filepath.Join(dir, "releases.json")
	for path, body := range map[string]string{tf: tagsJSON("v0.6.3"), rf: relsJSON()} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	args := []string{"-repo", "o/r", "-tags", tf, "-releases", rf, "-now", now}
	check := func(state string, want int, args []string) {
		t.Helper()
		var out, errb bytes.Buffer
		if got := run(args, &out, &errb); got != want {
			t.Errorf("%s: exit %d, want %d (stdout %q stderr %q)", state, got, want, out.String(), errb.String())
		}
	}
	check("default absent", 1, args)
	check("named file absent", 2, append(args, "-skipped", filepath.Join(dir, "nope.txt")))
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, skippedFile), []byte("v0.6.3 never published\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("default present", 0, args)
	check("unreadable (a directory)", 2, append(args, "-skipped", dir))
}

// Each case is one repository state: the exit code and the violation lines, in order.
func TestRun(t *testing.T) {
	for name, tc := range map[string]struct {
		tags, rels string
		want       int
		lines      []string
	}{
		"clean": {
			tagsJSON("v0.2.0", "v0.2.1"),
			relsJSON(rel("v0.2.1", false, false, "2026-10-02T00:00:00Z", "2026-10-02T00:10:00Z"), rel("v0.2.0", false, false, "2026-10-01T00:00:00Z", "2026-10-01T00:10:00Z")),
			0, nil,
		},
		"tag with no release": {
			tagsJSON("v0.2.8"), relsJSON(),
			1, []string{"R1 o/r v0.2.8: tag has no release"},
		},
		"non-rc draft-only tag younger than 2h": {
			tagsJSON("v0.2.8"), relsJSON(rel("v0.2.8", true, false, "2026-10-31T11:30:00Z", "")),
			0, nil,
		},
		"non-rc draft-only tag older than 2h is R3 only": {
			tagsJSON("v0.2.8"), relsJSON(rel("v0.2.8", true, false, "2026-10-31T09:00:00Z", "")),
			1, []string{"R3 o/r v0.2.8: draft release last touched 2026-10-31T09:00:00Z, 3h0m0s old (limit 2h0m0s)"},
		},
		"old commit, fresh asset upload keeps a draft young": {
			tagsJSON("v0.2.8"), relsJSON(withAsset(rel("v0.2.8", true, false, "2026-09-01T00:00:00Z", ""), "2026-10-31T11:00:00Z", "2026-10-31T11:20:00Z")),
			0, nil,
		},
		"old commit, old asset: R3 shows the asset time": {
			tagsJSON("v0.2.8"), relsJSON(withAsset(rel("v0.2.8", true, false, "2026-09-01T00:00:00Z", ""), "2026-10-31T08:00:00Z", "2026-10-31T08:30:00Z")),
			1, []string{"R3 o/r v0.2.8: draft release last touched 2026-10-31T08:30:00Z, 3h30m0s old (limit 2h0m0s)"},
		},
		"rc tag with no release is exempt": {
			tagsJSON("v0.3.0-rc1"), relsJSON(),
			0, nil,
		},
		"rc draft older than 2h": {
			tagsJSON("v0.3.0-rc1"), relsJSON(rel("v0.3.0-rc1", true, true, "2026-10-31T09:59:00Z", "")),
			1, []string{"R3 o/r v0.3.0-rc1: draft release last touched 2026-10-31T09:59:00Z, 2h1m0s old (limit 2h0m0s)"},
		},
		"rc draft younger than 2h": {
			tagsJSON("v0.3.0-rc1"), relsJSON(rel("v0.3.0-rc1", true, true, "2026-10-31T10:30:00Z", "")),
			0, nil,
		},
		"draft exactly 2h is not a violation": {
			tagsJSON("v0.2.9"),
			relsJSON(rel("v0.2.9", false, false, "2026-10-01T00:00:00Z", "2026-10-01T00:10:00Z"), rel("v0.3.0", true, false, "2026-10-31T10:00:00Z", "")),
			0, nil,
		},
		"out of order publication": {
			tagsJSON("v0.2.9", "v0.2.10"),
			relsJSON(
				rel("v0.2.10", false, false, "2026-10-01T00:00:00Z", "2026-10-01T00:10:00Z"),
				rel("v0.2.9", false, false, "2026-10-02T00:00:00Z", "2026-10-02T00:10:00Z")),
			1, []string{"R2 o/r v0.2.9: published 2026-10-02T00:10:00Z, after v0.2.10 (2026-10-01T00:10:00Z)"},
		},
		"rc releases are outside the order": {
			tagsJSON("v0.2.0", "v0.3.0-rc1"),
			relsJSON(
				rel("v0.3.0-rc1", false, true, "2026-10-01T00:00:00Z", "2026-10-03T00:10:00Z"),
				rel("v0.2.0", false, false, "2026-10-02T00:00:00Z", "2026-10-02T00:10:00Z")),
			0, nil,
		},
		"not a semver tag": {
			tagsJSON("v1", "v0.2.0-beta"), relsJSON(),
			1, []string{"R1 o/r v0.2.0-beta: not a vX.Y.Z[-rcN] tag", "R1 o/r v1: not a vX.Y.Z[-rcN] tag"},
		},
		"malformed releases json": {
			tagsJSON(), `{"not":"pages"`,
			2, nil,
		},
		"malformed tags json": {
			`[{"ref":1}]`, relsJSON(),
			2, nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			tf, rf := filepath.Join(dir, "tags.json"), filepath.Join(dir, "releases.json")
			if err := os.WriteFile(tf, []byte(tc.tags), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rf, []byte(tc.rels), 0o600); err != nil {
				t.Fatal(err)
			}
			var out, errb bytes.Buffer
			got := run([]string{"-repo", "o/r", "-tags", tf, "-releases", rf, "-now", now}, &out, &errb)
			if got != tc.want {
				t.Fatalf("exit %d, want %d (stdout %q stderr %q)", got, tc.want, out.String(), errb.String())
			}
			want := strings.Join(tc.lines, "\n")
			if want != "" {
				want += "\n"
			}
			if out.String() != want {
				t.Errorf("stdout:\n%s\nwant:\n%s", out.String(), want)
			}
		})
	}
}

func TestRunUsageIsExit2(t *testing.T) {
	var out, errb bytes.Buffer
	if got := run([]string{"-repo", "o/r"}, &out, &errb); got != 2 {
		t.Errorf("exit %d, want 2", got)
	}
	if got := run([]string{"-tags", "a", "-releases", "b", "-now", "yesterday"}, &out, &errb); got != 2 {
		t.Errorf("bad -now: exit %d, want 2", got)
	}
}

// Versions compare by number, not text, and an rc sorts below its release.
func TestCompare(t *testing.T) {
	order := []string{"v0.2.9", "v0.2.10", "v0.3.0-rc1", "v0.3.0-rc2", "v0.3.0", "v1.0.0"}
	for i := 1; i < len(order); i++ {
		a, _ := parseVersion(order[i-1])
		b, _ := parseVersion(order[i])
		if compare(a, b) >= 0 || compare(b, a) <= 0 {
			t.Errorf("%s should sort below %s", order[i-1], order[i])
		}
	}
}
