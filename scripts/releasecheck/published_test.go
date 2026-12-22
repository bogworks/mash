package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/release"
)

// declareRelease writes what a release's commit declares about itself, which re-verifying it once published reads.
func declareRelease(t *testing.T, repo string, targets []release.Target) (build, checks string) {
	t.Helper()
	build = "package release\n\nconst Toolchain = \"" + release.Toolchain + "\"\n\nvar Programs = []string{\"mash\", \"mashctl\", \"mash-mail\"}\n"
	checks = "package release\n\nvar Targets = []Target{"
	for _, tg := range targets {
		checks += "{\"" + tg.GOOS + "\", \"" + tg.GOARCH + "\"}, "
	}
	checks += "}\n"
	write(t, repo, "internal/release/build.go", build)
	write(t, repo, "internal/release/checks.go", checks)
	return build, checks
}

// An X that declares another asset set than this checkout (darwin amd64 too, as 0.6.4 does): its published release is
// held to that set, while the same assets as a draft, the candidate being made, are refused.
func TestAssets_onlyAPublishedReleaseIsHeldToTheAssetSetOfX(t *testing.T) {
	for _, draft := range []bool{false, true} {
		f := newFixture(t)
		build, checks := declareRelease(t, f.repo, append([]release.Target{{GOOS: "darwin", GOARCH: "amd64"}}, release.Targets...))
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
		setAssets(t, f, nil)
		f.attachSig(t, mustSign(t, keyOfFixture(t, f), string(sumsOfFixture(t, f))), draft)
		restore()
		ours := len(release.Binaries())

		err = checkAssets(context.Background(), f.o)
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

// A published release whose commit declares nothing readable is not judged by this checkout's set instead.
func TestAssets_aPublishedReleaseWithNoDeclarationsIsNotDecided(t *testing.T) {
	f := newFixture(t)
	gitT(t, f.repo, "rm", "-q", "-r", "internal/release")
	gitT(t, f.repo, "commit", "-q", "-m", "no declarations")
	gitT(t, f.repo, "push", "-q", "origin", "main")
	f.x = gitT(t, f.repo, "rev-parse", "HEAD")
	gitT(t, f.repo, "tag", "-f", "-s", "v0.1.0", "-m", "release", f.x)
	gitT(t, f.repo, "push", "-q", "-f", "origin", "v0.1.0")
	write(t, filepath.Dir(f.o.GH), "x", f.x)
	f.o.X = f.x
	setAssets(t, f, nil)
	f.editAssets(t, func(s string) string { return strings.Replace(s, `"isDraft":true`, `"isDraft":false`, 1) })
	if err := checkAssets(context.Background(), f.o); exitCode(err) != 4 {
		t.Errorf("want exit 4, got %d: %v", exitCode(err), err)
	}
}
