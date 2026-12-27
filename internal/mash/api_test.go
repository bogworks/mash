package mash

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The exported names of the package, with their signatures, are the list in testdata/api.txt. A name that others use is
// hard to take back (ADR 0300): a change here is a change of the public package.
func TestExportedNames(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no Go files: %v", err)
	}
	fset := token.NewFileSet()
	var got []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, exported(t, fset, file)...)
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

// exported is one line for each exported name that file declares.
func exported(t *testing.T, fset *token.FileSet, file *ast.File) []string {
	t.Helper()
	show := func(n any) string {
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

// exportedType is the lines of one exported type: itself, and its exported fields or methods.
func exportedType(show func(any) string, s *ast.TypeSpec) []string {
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
	return out
}
