package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The command words of a hint: the binary and up to two words, each read whole, a digit or an underscore in it too. What
// follows them may be anything that ends a word, an address included; a dot before a letter does not end one, so
// "acme.demo" is not a command word.
const (
	hintWord     = `[a-z][\w-]*`
	hintWords    = `(mashctl|mash) (` + hintWord + `(?: ` + hintWord + `)?)(?:$|[\s,;"'\\)]|\.(?:\s|$))`
	hintInSource = `(?:^|&& |with: |: |run )` + hintWords
	hintInSpec   = `(?:hint: |&& |"hint": ")` + hintWords
)

// hintCommands adds the commands pattern finds in s to named: binary and command words -> where.
func hintCommands(named map[[2]string]string, pattern, s, where string) {
	for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(s, -1) {
		// "mash is not set up here" is prose, and so are a usage message that says what a command needs and a sentence
		// that says to run one again.
		if words := strings.Fields(m[2]); words[0] != "is" && !slices.Contains(words, "needs") && !slices.Contains(words, "again") {
			named[[2]string{m[1], m[2]}] = where
		}
	}
}

// constString is the value of e when it is a string that the files fix: a literal, a constant of consts, or those joined
// with +.
func constString(e ast.Expr, consts map[string]ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			s, err := strconv.Unquote(x.Value)
			return s, err == nil
		}
	case *ast.ParenExpr:
		return constString(x.X, consts)
	case *ast.Ident:
		// The parser resolves a name declared in the same file: a variable there is not the constant of that name.
		if def := consts[x.Name]; def != nil && (x.Obj == nil || x.Obj.Kind == ast.Con) {
			return constString(def, consts)
		}
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			l, lok := constString(x.X, consts)
			r, rok := constString(x.Y, consts)
			return l + r, lok && rok
		}
	}
	return "", false
}

// sourceStrings gives yield every string written under n. Of a chain of +, the constant parts that are next to each
// other are one string, as the program prints them.
func sourceStrings(n ast.Node, consts map[string]ast.Expr, yield func(string)) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BasicLit:
			if s, ok := constString(x, consts); ok {
				yield(s)
			}
		case *ast.BinaryExpr:
			if x.Op != token.ADD {
				return true
			}
			var parts []ast.Expr
			var split func(ast.Expr)
			split = func(e ast.Expr) {
				if b, ok := e.(*ast.BinaryExpr); ok && b.Op == token.ADD {
					split(b.X)
					split(b.Y)
					return
				}
				parts = append(parts, e)
			}
			split(x)
			run := ""
			for _, p := range parts {
				if s, ok := constString(p, consts); ok {
					run += s
					continue
				}
				yield(run)
				run = ""
				sourceStrings(p, consts, yield)
			}
			yield(run)
			return false
		}
		return true
	})
}

// sourceCommands adds the commands that the strings of the trees name to named.
func sourceCommands(named map[[2]string]string, trees map[string]*ast.File) {
	consts := map[string]ast.Expr{}
	for _, tree := range trees {
		ast.Inspect(tree, func(n ast.Node) bool {
			if d, ok := n.(*ast.GenDecl); ok && d.Tok == token.CONST {
				for _, spec := range d.Specs {
					v := spec.(*ast.ValueSpec)
					for i := range min(len(v.Names), len(v.Values)) {
						consts[v.Names[i].Name] = v.Values[i]
					}
				}
			}
			return true
		})
	}
	for f, tree := range trees {
		sourceStrings(tree, consts, func(s string) { hintCommands(named, hintInSource, s, f) })
	}
}

// isCommand reports whether the words c name a command: its --help succeeds and names them, whole words. limits and
// doctor take any word before --help, so success alone does not tell. The second value is what the run printed.
func isCommand(t *testing.T, h *fleetEnv, c [2]string) (string, bool) {
	t.Helper()
	run := h.run
	if c[0] == "mash" {
		run = func(args ...string) (string, string, int) { return runMash(t, args...) }
	}
	words := strings.Fields(c[1])
	so, se, code := run(append(words, "--help")...)
	named := regexp.MustCompile(`(?:^|[^\w-])` + regexp.QuoteMeta(c[0]+" "+c[1]) + `(?:$|[^\w-])`)
	return so + se, code == 0 && named.MatchString(so)
}

// Every command that a mashctl hint names is a command of mashctl or of mash. Looked at: the strings of this package's
// source that start with one or follow "&& ", ": " or "run ", and the hints of spec/mashctl.json.
func TestEveryHintNamesARegisteredCommand(t *testing.T) {
	named := map[[2]string]string{}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	trees := map[string]*ast.File{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		tree, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		trees[f] = tree
	}
	sourceCommands(named, trees)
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
		"mashctl endpoint reissue2 acme.demo.bob":        "endpoint reissue2",
		"mashctl endpoint re_issue acme.demo.bob":        "endpoint re_issue",
		"mash key createNew --out X":                     "key createNew",
		"mashctl limits nonexistent acme.demo":           "limits nonexistent",
		"mashctl policy nonexistent ":                    "policy nonexistent",
		"mashctl nonexistent acme.demo.bob":              "nonexistent",
		"the key is gone; make one with: mash key frob ": "key frob",
		"mashctl limits appl":                            "limits appl",
		"mashctl doctor nonexistent":                     "doctor nonexistent",
		"mv -n a b && mashctl key create --out X":        "key create",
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

// A command that the source joins from constant strings is read whole.
func TestHintCommandCheckReadsJoinedStrings(t *testing.T) {
	const src = `package p

const sub = "frob"

const whole = "mashctl endpoint " + sub + " x"

func f(v string) {
	_ = "mashctl " + "endpoint " + "non" + "existent " + v
	_ = v + ("; run " + "mash key " + "gone2")
}
`
	tree, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	named := map[[2]string]string{}
	sourceCommands(named, map[string]*ast.File{"p.go": tree})
	want := map[[2]string]string{
		{"mashctl", "endpoint frob"}:        "p.go",
		{"mashctl", "endpoint nonexistent"}: "p.go",
		{"mash", "key gone2"}:               "p.go",
	}
	if !maps.Equal(named, want) {
		t.Fatalf("found %v, want %v", named, want)
	}
}
