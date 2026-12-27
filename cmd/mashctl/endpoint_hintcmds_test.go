package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Every command that a mashctl hint names is a command of mashctl or of mash. Looked at: the strings of this package's
// source that start with one or follow "with: ", and the hints of spec/mashctl.json.
func TestEveryHintNamesARegisteredCommand(t *testing.T) {
	// What follows the words is not another one: "mash is not installed" is prose, no command.
	const command = `(mashctl|mash) ([a-z][a-z-]*(?: [a-z][a-z-]*)?)(?:$|[,;"\n]| [^a-z])`
	inSource := regexp.MustCompile(`(?:^|with: )` + command)
	inSpec := regexp.MustCompile(`(?:hint: |&& |"hint": ")` + command)
	named := map[[2]string]string{} // binary and command words -> where
	add := func(re *regexp.Regexp, s, where string) {
		for _, m := range re.FindAllStringSubmatch(s, -1) {
			named[[2]string{m[1], m[2]}] = where
		}
	}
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
				// A usage message that says what a command needs is prose too.
				if s, err := strconv.Unquote(l.Value); err == nil && !strings.Contains(s, " needs ") {
					add(inSource, s, f)
				}
			}
			return true
		})
	}
	add(inSpec, string(mustRead(t, "../../spec/mashctl.json")), "spec/mashctl.json")
	if len(named) < 5 {
		t.Fatalf("only %v found", named)
	}
	h := newFleetEnv(t)
	_, _, noPolicy := h.run("policy", "--help") // a build without the policy tag has no such command
	for c, where := range named {
		words := strings.Fields(c[1])
		if c[0] == "mashctl" && words[0] == "policy" && noPolicy != 0 {
			continue
		}
		run := h.run
		if c[0] == "mash" {
			run = func(args ...string) (string, string, int) { return runMash(t, args...) }
		}
		if _, se, code := run(append(words, "--help")...); code != 0 {
			t.Errorf("%s: %s %s is no command: %d %q", where, c[0], c[1], code, se)
		}
	}
}
