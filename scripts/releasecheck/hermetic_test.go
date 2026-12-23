package main

import (
	"fmt"
	"os"
	"testing"

	"github.com/bogworks/mash/internal/testenv"
)

func TestMain(m *testing.M) {
	cleanup, err := testenv.HermeticGit()
	if err != nil {
		fmt.Fprintln(os.Stderr, "hermetic git:", err)
		os.Exit(1)
	}
	keys, err := os.MkdirTemp("", "releasecheck-sums-key-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "sums key:", err)
		cleanup()
		os.Exit(1)
	}
	if sharedSumsKey, sharedSumsKeyErr = makeSumsKey(keys, "sums-key"); sharedSumsKeyErr == nil {
		os.Setenv("RELEASE_SIGNING_KEY", sharedSumsKey.priv)
	}
	code := m.Run()
	os.RemoveAll(keys)
	cleanup()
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
