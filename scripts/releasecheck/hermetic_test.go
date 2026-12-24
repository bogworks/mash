package main

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/testenv"
)

func TestMain(m *testing.M) {
	// First: every temp folder below, the kept ones too (consumer results, a failed previous-release check), is under it.
	removeTemp, err := testenv.TempRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, "temp root:", err)
		os.Exit(1)
	}
	cleanup, err := testenv.HermeticGit()
	if err != nil {
		fmt.Fprintln(os.Stderr, "hermetic git:", err)
		os.Exit(1)
	}
	// One date for every commit and tag of this run: fixtures with the same content then have the same commit, and
	// memoBuild builds it once.
	date := fmt.Sprintf("%d +0000", time.Now().Unix())
	os.Setenv("GIT_AUTHOR_DATE", date)
	os.Setenv("GIT_COMMITTER_DATE", date)
	keyDir, err := os.MkdirTemp("", "releasecheck-sums-key-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "sums key:", err)
		cleanup()
		os.Exit(1)
	}
	if sharedSumsKey, sharedSumsKeyErr = makeSumsKey(keyDir, "sums-key"); sharedSumsKeyErr == nil {
		os.Setenv("RELEASE_SIGNING_KEY", sharedSumsKey.priv)
	}
	code := m.Run()
	os.RemoveAll(keyDir)
	cleanup()
	if err := removeTemp(); err != nil {
		fmt.Fprintln(os.Stderr, "temp root:", err)
		code = 1
	}
	os.Exit(code)
}

func TestGitIsHermetic(t *testing.T) {
	if got := os.Getenv("GIT_CONFIG_GLOBAL"); got != os.DevNull {
		t.Fatalf("GIT_CONFIG_GLOBAL = %q, want %q", got, os.DevNull)
	}
	out, _ := testenv.RunGit("config", "--global", "--list")
	if len(out) != 0 {
		t.Fatalf("global git config is not empty:\n%s", out)
	}
}
