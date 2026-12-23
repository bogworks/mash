package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// `mashctl init --help` explains the setup file (ADR 0263): a line for every key the reader accepts, "(optional)" on
// exactly those it may be without, and an example the reader accepts. The top-level help does not carry it.
func TestInitHelpExplainsTheSetupFile(t *testing.T) {
	a := &initer{t: t, env: map[string]string{"HOME": t.TempDir()}}
	out, errb, code := a.run("init", "--help")
	if code != 0 || errb != "" {
		t.Fatalf("exit %d, stderr %q", code, errb)
	}
	for _, l := range strings.Split(out, "\n") {
		if utf8.RuneCountInString(l) >= 80 {
			t.Errorf("line of %d columns: %q", utf8.RuneCountInString(l), l)
		}
	}
	if !strings.Contains(out, "holds paths and addresses, never keys") {
		t.Errorf("help does not say the file holds no keys:\n%s", out)
	}
	fields, example, ok := strings.Cut(out, "\nExample setup file:\n")
	if !ok {
		t.Fatalf("no example:\n%s", out)
	}
	for _, k := range setupKeys {
		m := regexp.MustCompile(`(?m)^  ` + k + ` +(\S.*)$`).FindStringSubmatch(fields)
		if m == nil {
			t.Errorf("no line for %s:\n%s", k, out)
			continue
		}
		if got := strings.HasPrefix(m[1], "(optional) "); got != setupOptional[k] {
			t.Errorf("%s: says optional %v, the reader has %v", k, got, setupOptional[k])
		}
	}
	var yml strings.Builder
	for _, l := range strings.Split(strings.TrimRight(example, "\n"), "\n") {
		yml.WriteString(strings.TrimPrefix(l, "  ") + "\n")
	}
	path := filepath.Join(t.TempDir(), "mash-setup.yaml")
	if err := os.WriteFile(path, []byte(yml.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	sf, err := loadSetup(path, a.env["HOME"])
	if err != nil || sf.owner != "acme" {
		t.Errorf("the example is not accepted: owner %q, %v\n%s", sf.owner, err, yml.String())
	}
	if top, _, _ := a.run("--help"); strings.Contains(top, "system_creds") {
		t.Errorf("the top-level help names setup fields:\n%s", top)
	}
}

// `mashctl help init` is `mashctl init --help`, setup-file text included.
func TestHelpInitIsInitHelp(t *testing.T) {
	a := &initer{t: t, env: map[string]string{"HOME": t.TempDir()}}
	want, _, _ := a.run("init", "--help")
	for _, args := range [][]string{{"help", "init"}, {"--help", "init"}, {"-h", "init"}} {
		out, errb, code := a.run(args...)
		if code != 0 || errb != "" || out != want {
			t.Errorf("%v: exit %d, stderr %q, stdout:\n%s", args, code, errb, out)
		}
	}
}
