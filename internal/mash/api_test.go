package mash

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The exported names of the package, with their signatures, are the list in testdata/api.txt. A name that others use is
// hard to take back (ADR 0300): a change here is a change of the public package. The declarations are sorted; the
// fields of a struct follow their type in the order it declares them.
func TestExportedNames(t *testing.T) {
	fset, files := sources(t)
	var got []string
	for _, file := range files {
		got = append(got, exported(t, fset, file, nil)...)
	}
	slices.Sort(got)
	want, err := os.ReadFile(filepath.Join("testdata", "api.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if list := strings.Join(got, "\n") + "\n"; list != string(want) {
		t.Errorf("the exported names differ from testdata/api.txt; they are now:\n%s", list)
	}
}

// A program that imports the package needs no name of another module: what an exported name's line shows is of this
// package or of the standard library.
func TestNoTypeOfAnotherModule(t *testing.T) {
	fset, files := sources(t)
	for _, file := range files {
		for _, bad := range outside(t, fset, file) {
			t.Errorf("%s: %s", fset.Position(file.Pos()).Filename, bad)
		}
	}
	// The check itself, on sources that it has to refuse or to pass.
	for _, c := range []struct {
		name, src string
		want      []string
	}{
		{"a renamed import", `import n "github.com/nats-io/nats.go"
func F(c *n.Conn) {}`, []string{"n.Conn"}},
		{"an embedded field", `import "github.com/bogworks/mash/internal/endpoint"
type T struct{ *endpoint.Endpoint }`, []string{"endpoint.Endpoint"}},
		{"a name that is not the path's last element", `import "github.com/nats-io/nats.go"
var V *nats.Conn`, []string{"nats.Conn"}},
		{"a dot import", `import . "context"`, []string{`dot import of "context"`}},
		{"clean", `import (
	"context"
	"math/rand/v2"

	"github.com/bogworks/mash/internal/endpoint"
)
type T struct {
	R  *rand.Rand
	ep *endpoint.Endpoint
}
func F(ctx context.Context) { _ = endpoint.DevVersion }`, nil},
	} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "src.go", "package p\n"+c.src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := outside(t, fset, file); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// sources parses the files of the package that are no tests.
func sources(t *testing.T) (*token.FileSet, []*ast.File) {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil || len(names) == 0 {
		t.Fatalf("no Go files: %v", err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, f := range names {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	return fset, files
}

var majorVersion = regexp.MustCompile(`^v[0-9]+$`)

// outside is each selector in a line of file's exported names that is not one of a standard-library import, and each
// dot import. It does not guess the name of another package: what is not a standard-library import is refused.
func outside(t *testing.T, fset *token.FileSet, file *ast.File) []string {
	t.Helper()
	var out []string
	std := map[string]bool{} // the names under which file imports the standard library
	for _, im := range file.Imports {
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		name := path.Base(p)
		if majorVersion.MatchString(name) {
			name = path.Base(path.Dir(p))
		}
		if im.Name != nil {
			name = im.Name.Name
		}
		if name == "." {
			out = append(out, "dot import of "+im.Path.Value)
		}
		// A dot in the first element is another module, this one included.
		if first, _, _ := strings.Cut(p, "/"); !strings.Contains(first, ".") {
			std[name] = true
		}
	}
	exported(t, fset, file, func(n ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok {
				// Obj is nil for a name that the file does not declare, as that of an import.
				if x, ok := s.X.(*ast.Ident); ok && x.Obj == nil && !std[x.Name] {
					out = append(out, x.Name+"."+s.Sel.Name)
				}
			}
			return true
		})
	})
	return out
}

// exported is one entry for each exported name that file declares: a line, and for a struct or an interface its type's
// line followed by those of its fields or methods. see, when not nil, is called with each node that a line shows.
func exported(t *testing.T, fset *token.FileSet, file *ast.File, see func(ast.Node)) []string {
	t.Helper()
	show := func(n ast.Node) string {
		if see != nil {
			see(n)
		}
		var b bytes.Buffer
		if err := printer.Fprint(&b, fset, n); err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(b.String()), " ")
	}
	var out []string
	for _, d := range file.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if !d.Name.IsExported() {
				continue
			}
			line := "func "
			if d.Recv != nil {
				recv := show(d.Recv.List[0].Type)
				if !ast.IsExported(strings.TrimPrefix(recv, "*")) {
					continue
				}
				line += "(" + recv + ") "
			}
			out = append(out, line+d.Name.Name+strings.TrimPrefix(show(d.Type), "func"))
		case *ast.GenDecl:
			var typ ast.Expr // a const without a type and a value repeats those above it
			var values []ast.Expr
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					if s.Name.IsExported() {
						out = append(out, exportedType(show, s)...)
					}
				case *ast.ValueSpec:
					if d.Tok == token.VAR || s.Type != nil || len(s.Values) > 0 {
						typ, values = s.Type, s.Values
					}
					for i, n := range s.Names {
						if !n.IsExported() {
							continue
						}
						line := d.Tok.String() + " " + n.Name
						if typ != nil {
							line += " " + show(typ)
						}
						if i < len(values) {
							line += " = " + show(values[i])
						}
						out = append(out, line)
					}
				}
			}
		}
	}
	return out
}

// exportedType is the entry of one exported type: itself, and its exported fields in their order or its methods sorted.
func exportedType(show func(ast.Node) string, s *ast.TypeSpec) []string {
	name := "type " + s.Name.Name
	if s.TypeParams != nil {
		var params []string
		for _, p := range s.TypeParams.List {
			for _, n := range p.Names {
				params = append(params, n.Name+" "+show(p.Type))
			}
		}
		name += "[" + strings.Join(params, ", ") + "]"
	}
	if s.Assign.IsValid() {
		name += " ="
	}
	var fields []*ast.Field
	var kind, of string
	switch x := s.Type.(type) {
	case *ast.StructType:
		fields, kind, of = x.Fields.List, "struct", "field "
	case *ast.InterfaceType:
		fields, kind, of = x.Methods.List, "interface", "method "
	default:
		return []string{name + " " + show(s.Type)}
	}
	out := []string{name + " " + kind}
	for _, f := range fields {
		tag := ""
		if f.Tag != nil {
			tag = " " + f.Tag.Value
		}
		if len(f.Names) == 0 { // embedded: it brings its exported names with it
			out = append(out, of+s.Name.Name+" embeds "+show(f.Type)+tag)
		}
		for _, n := range f.Names {
			if n.IsExported() {
				out = append(out, of+s.Name.Name+"."+n.Name+" "+show(f.Type)+tag)
			}
		}
	}
	if kind == "interface" { // the order of methods means nothing
		slices.Sort(out[1:])
	}
	return []string{strings.Join(out, "\n")}
}
