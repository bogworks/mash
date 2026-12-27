package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/release"
)

// declareRelease writes what a release's commit declares about itself, which re-verifying it once published reads.
func declareRelease(t *testing.T, repo string, targets []release.Target) (build, checks string) {
	t.Helper()
	build = "package release\n\nconst Toolchain = \"" + release.Toolchain + "\"\n\nconst VersionVar = \"" + release.VersionVar + "\"\n\nvar Programs = []string{\"mash\", \"mashctl\", \"mash-mail\"}\n"
	checks = "package release\n\nvar Targets = []Target{"
	for _, tg := range targets {
		checks += "{\"" + tg.GOOS + "\", \"" + tg.GOARCH + "\"}, "
	}
	checks += "}\n"
	write(t, repo, "internal/release/build.go", build)
	write(t, repo, "internal/release/checks.go", checks)
	return build, checks
}

// An X that declares another toolchain and asset set than this checkout (darwin amd64 too, as 0.6.4 does): its published
// release is held to those, while the same assets as a draft, the candidate being made, are refused. Both are built by
// release.BuildCmd with the Go X declares.
// Not parallel: --assets on a published release swaps internal/release's package variables (release.AsReleased).
func TestAssets_onlyAPublishedReleaseIsHeldToTheAssetSetOfX(t *testing.T) {
	t.Setenv("GOPROXY", "off") // theirs is never looked for on a network
	// A go that records each call's toolchain and subcommand, a line a call, and, for a build, writes the asset's name
	// to what -o names.
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	t.Setenv("FAKE_GO_CALLS", calls) // BuildCmd keeps it: it drops only GO* and CGO_* variables
	if err := writeExec(filepath.Join(bin, "go"), []byte("#!/bin/sh\necho \"$GOTOOLCHAIN $1\" >> \"$FAKE_GO_CALLS\"\n"+
		"o=\nfor a; do [ \"$o\" = -o ] && printf %s \"${a##*/}-$GOOS-$GOARCH\" > \"$a\"; o=$a; done\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, draft := range []bool{false, true} {
		f := newFixture(t)
		build, checks := declareRelease(t, f.repo, append([]release.Target{{GOOS: "darwin", GOARCH: "amd64"}}, release.Targets...))
		const theirs = "go1.20.1"
		write(t, f.repo, "internal/release/build.go", strings.Replace(build, release.Toolchain, theirs, 1))
		gitT(t, f.repo, "add", "internal/release")
		gitT(t, f.repo, "commit", "-q", "-m", "four platforms")
		gitT(t, f.repo, "push", "-q", "origin", "main")
		f.x = gitT(t, f.repo, "rev-parse", "HEAD")
		gitT(t, f.repo, "tag", "-f", "-s", "v0.1.0", "-m", "release", f.x)
		gitT(t, f.repo, "push", "-q", "-f", "origin", "v0.1.0")
		write(t, filepath.Dir(f.o.GH), "x", f.x)
		f.o.X = f.x

		restore, err := release.AsReleased([]byte(build), []byte(checks))
		if err != nil {
			t.Fatal(err)
		}
		// Made-up hashes: a real build of x would download the Go it declares.
		hashes := map[release.Binary]string{}
		for _, b := range release.Binaries() {
			hashes[b] = shaOf(b.AssetName())
		}
		setAssetsOf(t, f, hashes, nil)
		f.attachSig(t, mustSign(t, keyOfFixture(t, f), string(sumsOfFixture(t, f))), draft)
		restore()
		ours := len(release.Binaries())

		// The real release.BuildCmd builds, and the go it runs answers with the hashes above.
		f.realBuilds()
		write(t, bin, "calls", "")

		err = checkAssets(context.Background(), f.o)
		got, rerr := os.ReadFile(calls)
		if rerr != nil {
			t.Fatal(rerr)
		}
		built := false
		for _, line := range strings.Split(strings.TrimSuffix(string(got), "\n"), "\n") {
			toolchain, sub, _ := strings.Cut(line, " ") // an unset GOTOOLCHAIN leaves it empty
			if toolchain != theirs {
				t.Errorf("draft=%v: go %s ran with toolchain %q, want %s", draft, sub, toolchain, theirs)
			}
			built = built || sub == "build"
		}
		if !built {
			t.Errorf("draft=%v: no go build was run: %q", draft, got)
		}
		switch {
		case !draft && err != nil:
			t.Errorf("published: %v", err)
		case draft && (exitCode(err) != 3 || !strings.Contains(err.Error(), "mash-darwin-amd64")):
			t.Errorf("draft: want a refusal naming mash-darwin-amd64, got %v", err)
		}
		if len(release.Binaries()) != ours {
			t.Error("the checkout's asset set was not restored")
		}
	}
}

// A candidate that is not a published release is refused when it declares another Go than this checkout, before the tag
// and as a draft, although every build of it would use the Go it declares.
func TestCandidateWithAnotherToolchainIsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const theirs = "go1.20.1"
	build, _ := declareRelease(t, f.repo, release.Targets)
	write(t, f.repo, "internal/release/build.go", strings.Replace(build, release.Toolchain, theirs, 1))
	gitT(t, f.repo, "add", "internal/release")
	gitT(t, f.repo, "commit", "-q", "-m", "another toolchain")
	gitT(t, f.repo, "push", "-q", "origin", "main")
	f.x = gitT(t, f.repo, "rev-parse", "HEAD")
	f.o.X = f.x
	f.setCI(release.RequiredChecks...)
	write(t, filepath.Dir(f.o.GH), "x", f.x)
	// Theirs is never downloaded: the builds are faked, and succeed.
	f.o.build = func(_ context.Context, _, out, _, _, version, commit string) (string, error) {
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return "", err
		}
		return "same", writeExec(out, []byte("#!/bin/sh\necho 'mash v"+version+" ("+shortCommit(commit)+")'\n"))
	}
	want := "declares Go toolchain " + theirs + ", this checkout " + release.Toolchain
	if err := f.check(); exitCode(err) != 3 || !strings.Contains(err.Error(), want) {
		t.Errorf("before the tag: want exit 3 naming both toolchains, got %d: %v", exitCode(err), err)
	}
	gitT(t, f.repo, "tag", "-f", "-s", "v0.1.0", "-m", "release", f.x)
	gitT(t, f.repo, "push", "-q", "-f", "origin", "v0.1.0")
	write(t, filepath.Dir(f.o.GH), "assets.json", `{"isDraft":true,"assets":[]}`)
	if err := checkAssets(context.Background(), f.o); exitCode(err) != 3 || !strings.Contains(err.Error(), want) {
		t.Errorf("draft: want exit 3 naming both toolchains, got %d: %v", exitCode(err), err)
	}
}

// A published release whose commit declares nothing readable is not judged by this checkout's set instead.
func TestAssets_aPublishedReleaseWithNoDeclarationsIsNotDecided(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	setAssets(t, f, nil) // while the source can still be built: a build reads its declarations too
	gitT(t, f.repo, "rm", "-q", "-r", "internal/release")
	gitT(t, f.repo, "commit", "-q", "-m", "no declarations")
	gitT(t, f.repo, "push", "-q", "origin", "main")
	f.x = gitT(t, f.repo, "rev-parse", "HEAD")
	gitT(t, f.repo, "tag", "-f", "-s", "v0.1.0", "-m", "release", f.x)
	gitT(t, f.repo, "push", "-q", "-f", "origin", "v0.1.0")
	write(t, filepath.Dir(f.o.GH), "x", f.x)
	f.o.X = f.x
	f.editAssets(t, func(s string) string { return strings.Replace(s, `"isDraft":true`, `"isDraft":false`, 1) })
	if err := checkAssets(context.Background(), f.o); exitCode(err) != 4 {
		t.Errorf("want exit 4, got %d: %v", exitCode(err), err)
	}
}

// The first read decides what to build with. If it fails or says nothing and the later read says published, x's
// declarations were not used, so the gate does not decide.
func TestAssets_aPublishedReleaseTheFirstReadMissedIsNotDecided(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]string{"fails": "exit 1", "is malformed": "echo '{}'; exit 0"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			setAssets(t, f, nil)
			f.attachSig(t, mustSign(t, keyOfFixture(t, f), string(sumsOfFixture(t, f))), false)
			dir := filepath.Dir(f.o.GH)
			write(t, dir, "gh-first", "#!/bin/sh\ncase \"$*\" in *\"--json isDraft\") "+first+" ;; esac\nexec \""+f.o.GH+"\" \"$@\"\n")
			f.o.GH = filepath.Join(dir, "gh-first")
			if err := os.Chmod(f.o.GH, 0o755); err != nil {
				t.Fatal(err)
			}
			err := checkAssets(context.Background(), f.o)
			if exitCode(err) != 4 || !strings.Contains(err.Error(), "run it again") {
				t.Errorf("want exit 4, got %d: %v", exitCode(err), err)
			}
		})
	}
}

// The later read must say whether the release is published: an absent or null isDraft is not "published".
// Not parallel: --assets on a published release swaps internal/release's package variables (release.AsReleased).
func TestAssets_aLaterReadThatDoesNotSayWhetherItIsPublishedIsNotDecided(t *testing.T) {
	for name, field := range map[string]string{"absent": ``, "null": `,"isDraft":null`} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			setAssets(t, f, nil)
			f.attachSig(t, mustSign(t, keyOfFixture(t, f), string(sumsOfFixture(t, f))), false)
			f.editAssets(t, func(s string) string {
				out := strings.Replace(s, `,"isDraft":false`, field, 1)
				if out == s {
					t.Fatalf("isDraft was not edited: %s", s)
				}
				return out
			})
			dir := filepath.Dir(f.o.GH)
			write(t, dir, "gh-first", "#!/bin/sh\ncase \"$*\" in *\"--json isDraft\") echo '{\"isDraft\":false}'; exit 0 ;; esac\nexec \""+f.o.GH+"\" \"$@\"\n")
			f.o.GH = filepath.Join(dir, "gh-first")
			if err := os.Chmod(f.o.GH, 0o755); err != nil {
				t.Fatal(err)
			}
			err := checkAssets(context.Background(), f.o)
			if exitCode(err) != 4 || !strings.Contains(err.Error(), "could not decide") || !strings.Contains(err.Error(), "isDraft is absent or null") {
				t.Errorf("want exit 4, got %d: %v", exitCode(err), err)
			}
		})
	}
}
