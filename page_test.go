package mash

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// publicPath is how a program imports the package.
const publicPath = "github.com/bogworks/mash"

// Every piece of Go on the page about the package compiles against the package as it is now.
func TestUserPageCompiles(t *testing.T) {
	page, err := os.ReadFile(filepath.Join(moduleRoot(t), "docs/go-package.md"))
	if err != nil {
		t.Fatal(err)
	}
	pieces := goPieces(string(page))
	// Each call of the package is shown, so an empty or misread page does not pass.
	all := strings.Join(pieces, "\n")
	for _, call := range []string{"mash.OptionsFromEnv(", "mash.Open(", "me.Close(", "me.Hold(", "me.Receive(", "me.Fetch(",
		"me.Confirm(", "me.Send(", "me.Ask(", "me.NextPrompt(", "p.Answer(", "me.Who("} {
		if !strings.Contains(all, call) {
			t.Errorf("no piece of the page calls %s)", call)
		}
	}
	check, helpers := pieceChecker(t), ""
	for i, p := range pieces {
		if strings.HasPrefix(p, "func ") {
			helpers += p + "\n\n"
		}
		if err := check(p, helpers); err != nil {
			t.Errorf("piece %d of the page: %v\n%s", i+1, err, p)
		}
	}
}

// The check above refuses what a reader could not compile.
func TestUserPageCheckRefuses(t *testing.T) {
	check := pieceChecker(t)
	for _, c := range []struct{ piece, want string }{
		{"return me.Hold(ctx)", ""},
		{"return me.Take(ctx)", "me.Take undefined"},
		{"n, err := me.Send(ctx, m.From, \"x\", mash.SendOptions{})\nreturn err", "declared and not used: n"},
		{"return me.Confirm(m)", "not enough arguments"},
		{"package main\n\nimport \"github.com/bogworks/mash\"\n\nfunc main() { mash.Start() }", "undefined: mash.Start"},
		{"return (", "expected"},
		{"return retry(ctx, func() error { return me.Hold(ctx) })", "undefined: retry"},
	} {
		err := check(c.piece, "")
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%q: got %v, want %q", c.piece, err, c.want)
		}
	}
	if got := goPieces("```sh\nls\n```\n```go\na\n\nb\n```\ntext\n```go\nc\n```\n"); !reflect.DeepEqual(got, []string{"a\n\nb", "c"}) {
		t.Errorf("the pieces found: %q", got)
	}
}

// goPieces is the text of each fenced block of Go in a Markdown page.
func goPieces(page string) (pieces []string) {
	var piece []string
	in := false
	for line := range strings.Lines(page) {
		line = strings.TrimRight(line, "\r\n")
		switch {
		case !in && line == "```go":
			in, piece = true, nil
		case in && line == "```":
			in, pieces = false, append(pieces, strings.Join(piece, "\n"))
		case in:
			piece = append(piece, line)
		}
	}
	return pieces
}

// pieceChecker compiles a piece: a whole program as it is, other pieces in a function that has what the page says they
// have (ctx, me, save, and m, the mail that is answered). helpers are the functions that the page has shown so far.
func pieceChecker(t *testing.T) func(piece, helpers string) error {
	t.Helper()
	self := reflect.TypeFor[Endpoint]().PkgPath()
	std := []string{"context", "errors", "fmt", "log", "log/slog", "time"}
	fset := token.NewFileSet()
	imp := importerFor(t, fset, append([]string{self}, std...)...)
	return func(piece, helpers string) error {
		src := piece
		if !strings.HasPrefix(piece, "package ") {
			body := "func piece(ctx context.Context, me *mash.Endpoint, m *mash.Mail) error {\n" + piece + "\nreturn nil\n}\n"
			if strings.HasPrefix(piece, "func ") {
				body = ""
			}
			body = helpers + body
			src = "package p\n\nimport (\n"
			for _, path := range std {
				name := path[strings.LastIndex(path, "/")+1:]
				if path == "context" || regexp.MustCompile(`\b`+name+`\.`).MatchString(body) {
					src += strconv.Quote(path) + "\n"
				}
			}
			src += strconv.Quote(publicPath) + "\n)\n\nvar save func(*mash.Mail) error\n\n" + body
		}
		file, err := parser.ParseFile(fset, "piece.go", src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, i := range file.Imports {
			if i.Path.Value == strconv.Quote(publicPath) {
				i.Path.Value = strconv.Quote(self)
			}
		}
		_, err = (&types.Config{Importer: imp}).Check("piece", fset, []*ast.File{file}, nil)
		return err
	}
}

// moduleRoot is the folder of go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		if filepath.Dir(dir) == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = filepath.Dir(dir)
	}
}
