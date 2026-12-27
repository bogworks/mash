package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The command words of a hint: the binary and up to two words. What follows them may be anything that ends a word, an
// address included; a dot before a letter does not end one, so "acme.demo" is not a command word.
const (
	hintWords    = `(mashctl|mash) ([a-z][a-z-]*(?: [a-z][a-z-]*)?)(?:$|[\s,;"'\\)]|\.(?:\s|$))`
	hintInSource = `(?:^|with: )` + hintWords
	hintInSpec   = `(?:hint: |&& |"hint": ")` + hintWords
)

// hintCommands adds the commands pattern finds in s to named: binary and command words -> where.
func hintCommands(named map[[2]string]string, pattern, s, where string) {
	for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(s, -1) {
		// "mash is not set up here" is prose, and so is a usage message that says what a command needs.
		if words := strings.Fields(m[2]); words[0] != "is" && !slices.Contains(words, "needs") {
			named[[2]string{m[1], m[2]}] = where
		}
	}
}

// isCommand reports whether the words c name a command: its --help succeeds. limits takes any word before --help, so
// there the help has to name the command too. The second value is what the run printed.
func isCommand(t *testing.T, h *fleetEnv, c [2]string) (string, bool) {
	t.Helper()
	run := h.run
	if c[0] == "mash" {
		run = func(args ...string) (string, string, int) { return runMash(t, args...) }
	}
	words := strings.Fields(c[1])
	so, se, code := run(append(words, "--help")...)
	return so + se, code == 0 && (words[0] != "limits" || strings.Contains(so, c[0]+" "+c[1]))
}

// Every command that a mashctl hint names is a command of mashctl or of mash. Looked at: the strings of this package's
// source that start with one or follow "with: ", and the hints of spec/mashctl.json.
func TestEveryHintNamesARegisteredCommand(t *testing.T) {
	named := map[[2]string]string{}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		tree, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(tree, func(n ast.Node) bool {
			if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING {
				if s, err := strconv.Unquote(l.Value); err == nil {
					hintCommands(named, hintInSource, s, f)
				}
			}
			return true
		})
	}
	hintCommands(named, hintInSpec, string(mustRead(t, "../../spec/mashctl.json")), "spec/mashctl.json")
	if len(named) < 5 {
		t.Fatalf("only %v found", named)
	}
	h := newFleetEnv(t)
	h.env["MASH_FEATURES"] = "policy"
	_, _, noPolicy := h.run("policy", "--help") // a build without the policy tag has no such command
	for c, where := range named {
		if c[0] == "mashctl" && strings.Fields(c[1])[0] == "policy" && noPolicy != 0 {
			continue
		}
		if out, ok := isCommand(t, h, c); !ok {
			t.Errorf("%s: %s %s is no command: %q", where, c[0], c[1], out)
		}
	}
}

// The check above has to reject a wrong name whatever follows it.
func TestHintCommandCheckRejectsUnknownCommands(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_FEATURES"] = "policy"
	for hint, want := range map[string]string{
		"mashctl endpoint nonexistent acme.demo.bob":     "endpoint nonexistent",
		"mashctl limits nonexistent acme.demo":           "limits nonexistent",
		"mashctl policy nonexistent ":                    "policy nonexistent",
		"mashctl nonexistent acme.demo.bob":              "nonexistent",
		"the key is gone; make one with: mash key frob ": "key frob",
	} {
		named := map[[2]string]string{}
		hintCommands(named, hintInSource, hint, "here")
		if len(named) != 1 {
			t.Errorf("%q: found %v", hint, named)
		}
		for c := range named {
			if c[1] != want {
				t.Errorf("%q: found %q, want %q", hint, c[1], want)
			}
			if _, ok := isCommand(t, h, c); ok {
				t.Errorf("%q is taken for a command", hint)
			}
		}
	}
}
