package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/config"
)

// The test imports mash only for the variable and the line it names; the
// import boundary test looks at non-test files.

func TestHelpStillWarnsWhenEncryptionIsOff(t *testing.T) {
	t.Setenv(config.SkipEncryptionEnv, "1")
	var out, errb bytes.Buffer
	if code := run([]string{"--help"}, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := strings.Count(errb.String(), config.SkipEncryptionWarning); got != 1 {
		t.Errorf("warning printed %d times, stderr: %q", got, errb.String())
	}
	if !strings.Contains(out.String(), "Usage: mash-mail") {
		t.Errorf("help missing: %q", out.String())
	}
}

func TestBadArgumentsWarnOnce(t *testing.T) {
	t.Setenv(config.SkipEncryptionEnv, "1")
	var errb bytes.Buffer
	if code := run([]string{"x"}, strings.NewReader(""), &bytes.Buffer{}, &errb); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if got := strings.Count(errb.String(), config.SkipEncryptionWarning); got != 1 {
		t.Errorf("warning printed %d times, stderr: %q", got, errb.String())
	}
}
