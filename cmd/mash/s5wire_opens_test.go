package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// The command opens an endpoint through the door only (mashdoor.Open, ADR 0308): no use of an Open* of the endpoint
// package, under whatever name it is imported. An endpoint opened without commandOptions would not verify discovery, and
// would report nothing: every use of the door's Open must be a call whose Spec is written there, with Options that are a
// commandOptions call, or a local variable that the same function assigns only from one.
func TestEveryOpenHasTheCommandsOptions(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	doorOpens := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		names, doorNames := map[string]bool{}, map[string]bool{}
		for _, imp := range file.Imports {
			if imp.Path.Value == `"github.com/bogworks/mash/internal/mashdoor"` {
				name := "mashdoor"
				if imp.Name != nil {
					name = imp.Name.Name
				}
				if name == "." {
					t.Errorf("%s dot-imports the door, which hides its opens from this test", f)
				}
				doorNames[name] = true
				continue
			}
			if imp.Path.Value != `"github.com/bogworks/mash/internal/endpoint"` {
				continue
			}
			name := "endpoint"
			if imp.Name != nil {
				name = imp.Name.Name
			}
			if name == "." {
				t.Errorf("%s dot-imports the endpoint package, which hides its opens from this test", f)
			}
			names[name] = true
		}
		var stack []ast.Node
		called := map[ast.Expr]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			switch n := n.(type) {
			case *ast.CallExpr:
				fun := ast.Unparen(n.Fun)
				if isDoorOpen(fun, doorNames) {
					doorOpens++
					called[fun] = true
					if len(n.Args) == 0 || !specHasCommandOptions(n.Args[len(n.Args)-1], enclosingBody(stack)) {
						t.Errorf("%s opens through the door without commandOptions", fset.Position(n.Pos()))
					}
				}
			case *ast.SelectorExpr:
				if isOpen(n, names) {
					t.Errorf("%s opens an endpoint of the core, not through the door", fset.Position(n.Pos()))
				}
				// A call of it was visited first.
				if isDoorOpen(n, doorNames) && !called[n] {
					t.Errorf("%s uses the door's open other than by calling it", fset.Position(n.Pos()))
				}
			}
			return true
		})
	}
	if doorOpens == 0 {
		t.Error("found no open through the door: this test no longer looks at anything")
	}
}

// isOpen reports whether e names an Open* of the endpoint package, imported as one of names.
func isOpen(e ast.Expr, names map[string]bool) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || !strings.HasPrefix(sel.Sel.Name, "Open") {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Obj == nil && names[pkg.Name] // a local of the same name has an Obj
}

// isDoorOpen reports whether e names Open of the door, imported as one of names.
func isDoorOpen(e ast.Expr, names map[string]bool) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Open" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Obj == nil && names[pkg.Name]
}

// specHasCommandOptions reports whether e is a Spec literal whose Options come from commandOptions.
func specHasCommandOptions(e ast.Expr, body *ast.BlockStmt) bool {
	lit, ok := ast.Unparen(e).(*ast.CompositeLit)
	if !ok {
		return false
	}
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			return false
		}
		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Options" {
			return fromCommandOptions(kv.Value, body)
		}
	}
	return false
}

// enclosingBody is the body of the innermost function on stack, nil outside every function.
func enclosingBody(stack []ast.Node) *ast.BlockStmt {
	for i := len(stack) - 1; i >= 0; i-- {
		switch f := stack[i].(type) {
		case *ast.FuncLit:
			return f.Body
		case *ast.FuncDecl:
			return f.Body
		}
	}
	return nil
}

func isCommandOptionsCall(e ast.Expr) bool {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return false
	}
	fun, ok := call.Fun.(*ast.Ident)
	return ok && fun.Name == "commandOptions" && (fun.Obj == nil || fun.Obj.Kind == ast.Fun)
}

// fromCommandOptions reports whether e is a commandOptions call, or a variable declared in body whose declaration and
// every assignment give it one.
func fromCommandOptions(e ast.Expr, body *ast.BlockStmt) bool {
	if isCommandOptionsCall(e) {
		return true
	}
	v, ok := ast.Unparen(e).(*ast.Ident)
	if !ok || v.Obj == nil || body == nil || v.Obj.Pos() < body.Pos() || v.Obj.Pos() >= body.End() {
		return false
	}
	assigned, other := false, false
	check := func(lhs, rhs []ast.Expr) {
		for i, l := range lhs {
			if id, ok := l.(*ast.Ident); !ok || id.Obj != v.Obj {
				continue
			}
			if len(lhs) == len(rhs) && isCommandOptionsCall(rhs[i]) {
				assigned = true
			} else {
				other = true
			}
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			check(n.Lhs, n.Rhs)
		case *ast.ValueSpec:
			names := make([]ast.Expr, len(n.Names))
			for i, name := range n.Names {
				names[i] = name
			}
			check(names, n.Values)
		}
		return true
	})
	return assigned && !other
}
