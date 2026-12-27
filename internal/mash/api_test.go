package mash

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The exported names of the package, with their signatures, are the list in testdata/api.txt. A name that others use is
// hard to take back (ADR 0300): a change here is a change of the public package. The declarations are sorted; the
// fields of a struct follow their type in the order it declares them. An unexported alias is shown as what it stands for,
// and what an unexported type adds to the exported names (promoted fields and methods) has lines of its own.
func TestExportedNames(t *testing.T) {
	fset, files := sources(t)
	got, _ := surface(t, fset, files, importerFor(t, fset, "."))
	want, err := os.ReadFile(filepath.Join("testdata", "api.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if list := strings.Join(got, "\n") + "\n"; list != string(want) {
		t.Errorf("the exported names differ from testdata/api.txt; they are now:\n%s", list)
	}
}

// A program that imports the package needs no name of another module: what the exported names show, through aliases and
// embedded types too, is of this package or of the standard library.
func TestNoTypeOfAnotherModule(t *testing.T) {
	fset, files := sources(t)
	_, bad := surface(t, fset, files, importerFor(t, fset, "."))
	for _, b := range bad {
		t.Error(b)
	}
}

// The two checks above, on sources that they have to refuse, to pass or to list.
func TestExportedSurfaceSeesThrough(t *testing.T) {
	const nats, endpoint = "github.com/nats-io/nats.go", "github.com/bogworks/mash/internal/endpoint"
	fset := token.NewFileSet()
	imp := importerFor(t, fset, "context", "math/rand/v2", "sync", nats, endpoint)
	for _, c := range []struct {
		name, src string
		bad       []string // each has to be part of one finding; none: no finding
		lines     []string // each has to be a line of the list
		not       string   // no line may contain it
	}{
		{name: "a renamed import", src: `import n "github.com/nats-io/nats.go"
func F(c *n.Conn) {}`, bad: []string{"F: " + nats + ".Conn"}},
		{name: "a dot import", src: `import . "github.com/nats-io/nats.go"
var V *Conn`, bad: []string{"V: " + nats + ".Conn"}},
		{name: "an embedded field", src: `import "github.com/bogworks/mash/internal/endpoint"
type T struct{ *endpoint.Endpoint }`, bad: []string{"T: " + endpoint + ".Endpoint"}},
		{name: "an unexported alias", src: `import "github.com/nats-io/nats.go"
type c = nats.Conn
func F(x []*c) {}`, bad: []string{"F: " + nats + ".Conn"}, lines: []string{"func F(x []*nats.Conn)"}},
		{name: "an alias of an alias", src: `type a = b
type b = int
type T struct{ A a }`, lines: []string{"field T.A int"}},
		{name: "an embedded unexported alias", src: `import "github.com/nats-io/nats.go"
type c = nats.Conn
type T struct{ *c }`, bad: []string{"T: " + nats + ".Conn"}, lines: []string{"field T embeds *nats.Conn"}},
		{name: "promoted fields and methods", src: `import "github.com/nats-io/nats.go"
type inner struct {
	deeper
	C *nats.Conn
	n int
}
type deeper struct{ D int }
func (deeper) Deep() {}
func (*inner) Do(s *nats.Subscription) {}
type T struct{ inner }`,
			bad: []string{nats + ".Conn", nats + ".Subscription"},
			lines: []string{"field T embeds inner", "field T.C *nats.Conn", "field T.D int", "func (*T) Do(s *nats.Subscription)",
				"func (T) Deep()"}, not: "inner."},
		{name: "a method of an embedded foreign type behind an unexported struct", src: `import "github.com/nats-io/nats.go"
type inner struct{ *nats.Conn }
type T struct{ inner }`, bad: []string{nats + ".Conn"}},
		{name: "an unexported type in a result", src: `import "github.com/nats-io/nats.go"
type thing struct{}
func (*thing) Conn() *nats.Conn { return nil }
func F() *thing { return nil }`, bad: []string{nats + ".Conn"}, lines: []string{"func (*thing) Conn() *nats.Conn"}},
		{name: "an embedded unexported interface", src: `import "github.com/nats-io/nats.go"
type i interface{ M(*nats.Msg) }
type I interface{ i }`, bad: []string{nats + ".Msg"}, lines: []string{"type I interface\nmethod I embeds i", "method I.M(*nats.Msg)"}},
		{name: "a type argument and a constraint", src: `import "github.com/nats-io/nats.go"
type G[K any] struct{ V K }
var V G[nats.Msg]
func F[P interface{ *nats.Conn }](p P) {}`, bad: []string{"V: " + nats + ".Msg", "F: " + nats + ".Conn"}},
		{name: "clean", src: `import (
	"context"
	"math/rand/v2"
	"sync"

	"github.com/bogworks/mash/internal/endpoint"
)
type lock = sync.Mutex
type T struct {
	lock
	R  *rand.Rand
	ep *endpoint.Endpoint
}
func F(ctx context.Context) { _ = endpoint.DevVersion }`, lines: []string{"func (*T) Lock()", "func (*T) Unlock()"}},
	} {
		file, err := parser.ParseFile(fset, "src.go", "package p\n"+c.src, 0)
		if err != nil {
			t.Fatal(err)
		}
		lines, bad := surface(t, fset, []*ast.File{file}, imp)
		if len(c.bad) == 0 && len(bad) != 0 {
			t.Errorf("%s: refused: %q", c.name, bad)
		}
		for _, want := range c.bad {
			if !slices.ContainsFunc(bad, func(b string) bool { return strings.Contains(b, want) }) {
				t.Errorf("%s: %q does not report %q", c.name, bad, want)
			}
		}
		if c.not != "" && slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, c.not) }) {
			t.Errorf("%s: the list %q has a line with %q", c.name, lines, c.not)
		}
		for _, want := range c.lines {
			// An entry of the list has one line, or several for a struct or an interface.
			if !strings.Contains("\n"+strings.Join(lines, "\n")+"\n", "\n"+want+"\n") {
				t.Errorf("%s: the list %q has no line %q", c.name, lines, want)
			}
		}
	}
}

// importerFor reads the types of the packages and of all that they import from the compiler's export data.
func importerFor(t *testing.T, fset *token.FileSet, packages ...string) types.Importer {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list", "-export", "-deps", "-json=ImportPath,Export"}, packages...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	export := map[string]string{}
	for d := json.NewDecoder(bytes.NewReader(out)); ; {
		var p struct{ ImportPath, Export string }
		if err := d.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		export[p.ImportPath] = p.Export
	}
	return importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) { return os.Open(export[path]) })
}

// surface is the list of the exported names of the package that files make, and what of them shows a type of another
// module. It changes the syntax trees of files.
func surface(t *testing.T, fset *token.FileSet, files []*ast.File, imp types.Importer) (lines, bad []string) {
	t.Helper()
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	pkg, err := (&types.Config{Importer: imp}).Check("github.com/bogworks/mash/internal/mash", fset, files, info)
	if err != nil {
		t.Fatal(err)
	}
	w := &walker{pkg: pkg, seen: map[types.Type]bool{}}
	for _, name := range pkg.Scope().Names() {
		o := pkg.Scope().Lookup(name)
		if !o.Exported() {
			continue
		}
		w.at = name
		if tn, ok := o.(*types.TypeName); ok && !tn.IsAlias() {
			w.declared(tn.Type().(*types.Named), true)
		} else {
			w.walk(o.Type())
		}
	}
	// An unexported alias says nothing to a reader of the list: each use is printed as what it stands for.
	for id, o := range info.Uses {
		if tn, ok := o.(*types.TypeName); ok && tn.IsAlias() && !tn.Exported() && tn.Pkg() == pkg {
			id.Name = types.TypeString(types.Unalias(tn.Type()), w.qualifier)
		}
	}
	for _, file := range files {
		lines = append(lines, exported(t, fset, file)...)
	}
	lines = append(lines, w.lines...)
	slices.Sort(lines)
	return lines, w.bad
}

// walker follows every type that the exported names lead to.
type walker struct {
	pkg   *types.Package
	seen  map[types.Type]bool // walked; true: listed too
	at    string              // the exported name that led here
	lines []string            // the names that the syntax of a declaration does not show
	bad   []string
}

func (w *walker) qualifier(p *types.Package) string {
	if p == w.pkg {
		return ""
	}
	return p.Name()
}

func (w *walker) walk(typ types.Type) {
	switch x := types.Unalias(typ).(type) {
	case *types.Named:
		for a := range x.TypeArgs().Types() {
			w.walk(a)
		}
		switch p := x.Obj().Pkg(); {
		case p == nil: // error, comparable
		case p == w.pkg:
			if !x.Obj().Exported() { // an exported one is walked from its own name
				w.declared(x.Origin(), true)
			}
		default:
			// A dot in the first element is another module, this one included.
			if first, _, _ := strings.Cut(p.Path(), "/"); strings.Contains(first, ".") {
				w.bad = append(w.bad, w.at+": "+p.Path()+"."+x.Obj().Name())
			}
		}
	case *types.Pointer:
		w.walk(x.Elem())
	case *types.Slice:
		w.walk(x.Elem())
	case *types.Array:
		w.walk(x.Elem())
	case *types.Chan:
		w.walk(x.Elem())
	case *types.Map:
		w.walk(x.Key())
		w.walk(x.Elem())
	case *types.Signature:
		for p := range x.TypeParams().TypeParams() {
			w.walk(p.Constraint())
		}
		for v := range x.Params().Variables() {
			w.walk(v.Type())
		}
		for v := range x.Results().Variables() {
			w.walk(v.Type())
		}
	case *types.Struct:
		for f := range x.Fields() {
			if f.Embedded() {
				w.embedded(f.Type())
			} else if f.Exported() {
				w.walk(f.Type())
			}
		}
	case *types.Interface:
		for m := range x.ExplicitMethods() {
			if m.Exported() {
				w.walk(m.Type())
			}
		}
		for e := range x.EmbeddedTypes() {
			w.embedded(e)
		}
	case *types.Union:
		for term := range x.Terms() {
			w.walk(term.Type())
		}
	}
}

// embedded walks an embedded type. What an unexported one of this package brings is listed under the type that embeds
// it, so it gets no lines of its own here.
func (w *walker) embedded(typ types.Type) {
	t := types.Unalias(typ)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() == w.pkg && !n.Obj().Exported() {
		for a := range n.TypeArgs().Types() {
			w.walk(a)
		}
		w.declared(n.Origin(), false)
		return
	}
	w.walk(typ)
}

// declared walks a type of this package and, with list, lists what it has that the syntax of the exported declarations
// does not show: for an exported type what comes through an unexported embedded one, for an unexported type all of it.
func (w *walker) declared(n *types.Named, list bool) {
	if listed, ok := w.seen[n]; ok && (listed || !list) {
		return
	}
	w.seen[n] = list
	name, all := n.Obj().Name(), !n.Obj().Exported()
	for p := range n.TypeParams().TypeParams() {
		w.walk(p.Constraint())
	}
	w.walk(n.Underlying())
	if i, ok := n.Underlying().(*types.Interface); ok {
		for m := range i.Methods() { // the embedded ones too
			explicit := false
			for e := range i.ExplicitMethods() {
				explicit = explicit || e == m
			}
			if list && m.Exported() && (all || !explicit) {
				w.lines = append(w.lines, "method "+name+"."+m.Name()+w.signature(m))
			}
		}
		for m := range n.Methods() {
			w.walk(m.Type())
		}
		return
	}
	values := types.NewMethodSet(n)
	for s := range types.NewMethodSet(types.NewPointer(n)).Methods() {
		m := s.Obj().(*types.Func)
		if !m.Exported() {
			continue
		}
		w.walk(m.Type())
		if list && (all || len(s.Index()) > 1 && !n.Underlying().(*types.Struct).Field(s.Index()[0]).Exported()) {
			recv := "*" + name
			if values.Lookup(m.Pkg(), m.Name()) != nil {
				recv = name
			}
			w.lines = append(w.lines, "func ("+recv+") "+m.Name()+w.signature(m))
		}
	}
	if list {
		w.fields(n, n.Underlying(), all, map[types.Type]bool{})
	}
}

// fields lists the fields of s that a value of n has: all of them, or with all false those that are promoted through an
// unexported embedded field.
func (w *walker) fields(n *types.Named, s types.Type, all bool, seen map[types.Type]bool) {
	st, ok := s.(*types.Struct)
	if !ok || seen[s] {
		return
	}
	seen[s] = true
	for f := range st.Fields() {
		// Not a field that another of the same name hides.
		if o, _, _ := types.LookupFieldOrMethod(n, true, w.pkg, f.Name()); all && f.Exported() && o == f {
			w.lines = append(w.lines, "field "+n.Obj().Name()+"."+f.Name()+" "+types.TypeString(f.Type(), w.qualifier))
		}
		if f.Embedded() {
			under := f.Type().Underlying()
			if p, ok := under.(*types.Pointer); ok {
				under = p.Elem().Underlying()
			}
			w.fields(n, under, all || !f.Exported(), seen)
		}
	}
}

func (w *walker) signature(m *types.Func) string {
	return strings.TrimPrefix(types.TypeString(m.Type(), w.qualifier), "func")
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

// exported is one entry for each exported name that file declares: a line, and for a struct or an interface its type's
// line followed by those of its fields or methods.
func exported(t *testing.T, fset *token.FileSet, file *ast.File) []string {
	t.Helper()
	show := func(n ast.Node) string {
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
