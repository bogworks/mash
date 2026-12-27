package release

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"slices"
	"strconv"
)

// A published release is re-verified with the toolchain and asset set it was made with, which its own commit declares:
// Toolchain, Programs and VersionVar in build.go and Targets in checks.go, as this package's sources are at that commit.

// buildToolchain is the toolchain of BuildEnv and PinnedEnv: Toolchain, except inside AsReleased's span. BuildCmd
// takes the one the built source declares instead (SourceBuild).
var buildToolchain = Toolchain

// buildVersionVar is the variable BuildFlags stamps: VersionVar, except inside AsReleased's span. BuildCmd takes the
// built source's.
var buildVersionVar = VersionVar

// endpointVersionVar is what a release whose build.go declares no VersionVar stamped.
const endpointVersionVar = "github.com/bogworks/mash/internal/endpoint.Version"

// versionVarRE is what a VersionVar read from a release's commit may be: it becomes part of -ldflags.
var versionVarRE = regexp.MustCompile(`^github\.com/bogworks/mash/internal/[a-z0-9]+\.[A-Za-z0-9_]+$`)

var toolchainRE = regexp.MustCompile(`^go1\.[0-9]+(\.[0-9]+)?$`)

// plainNameRE is what a program, GOOS or GOARCH read from a release's commit may be: they become parts of output paths.
var plainNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// AsReleased makes Binaries, BuildEnv and BuildFlags follow what buildGo and checksGo (internal/release/build.go and
// checks.go at a release's commit) declare, until restore is called. It reads the sources and runs nothing from them.
// A declaration it cannot read is an error, and then nothing changes. It is not safe for concurrent use: only the gate
// calls it.
func AsReleased(buildGo, checksGo []byte) (restore func(), err error) {
	decl, err := declarations(buildGo, checksGo)
	if err != nil {
		return nil, err
	}
	tc, err := declaredToolchain(decl)
	if err != nil {
		return nil, err
	}
	programs, err := stringList(decl["Programs"])
	if err != nil {
		return nil, fmt.Errorf("no readable Programs: %w", err)
	}
	for _, p := range programs {
		if !plainNameRE.MatchString(p) {
			return nil, fmt.Errorf("no readable Programs: %q is not a plain name", p)
		}
	}
	versionVar, err := declaredVersionVar(decl)
	if err != nil {
		return nil, err
	}
	list, ok := decl["Targets"].(*ast.CompositeLit)
	if !ok || len(list.Elts) == 0 {
		return nil, errors.New("no readable Targets")
	}
	var targets []Target
	for _, e := range list.Elts {
		pair, err := stringList(e)
		if err != nil || len(pair) != 2 {
			return nil, errors.New("no readable Targets: each must be {GOOS, GOARCH}")
		}
		if !plainNameRE.MatchString(pair[0]) || !plainNameRE.MatchString(pair[1]) {
			return nil, fmt.Errorf("no readable Targets: {%q, %q} are not plain names", pair[0], pair[1])
		}
		targets = append(targets, Target{pair[0], pair[1]})
	}
	oldTC, oldPrograms, oldTargets, oldVar := buildToolchain, Programs, Targets, buildVersionVar
	buildToolchain, Programs, Targets, buildVersionVar = tc, programs, targets, versionVar
	return func() { buildToolchain, Programs, Targets, buildVersionVar = oldTC, oldPrograms, oldTargets, oldVar }, nil
}

// declarations are the values that srcs declare one name at a time, by name. A VersionVar declared any other way is
// an error: it must not pass for absent.
func declarations(srcs ...[]byte) (map[string]ast.Expr, error) {
	decl := map[string]ast.Expr{}
	for _, src := range srcs {
		f, err := parser.ParseFile(token.NewFileSet(), "", src, 0)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, s := range g.Specs {
				v, ok := s.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if len(v.Names) == 1 && len(v.Values) == 1 {
					decl[v.Names[0].Name] = v.Values[0]
				} else if slices.ContainsFunc(v.Names, func(n *ast.Ident) bool { return n.Name == "VersionVar" }) {
					return nil, errors.New("no readable VersionVar: it must be declared alone, with one value")
				}
			}
		}
	}
	return decl, nil
}

// declaredToolchain is the toolchain a release with these declarations is built with.
func declaredToolchain(decl map[string]ast.Expr) (string, error) {
	tc, err := stringLit(decl["Toolchain"])
	if err != nil || !toolchainRE.MatchString(tc) {
		return "", fmt.Errorf("no readable Toolchain (got %q)", tc)
	}
	return tc, nil
}

// declaredVersionVar is the variable a release with these declarations stamps.
func declaredVersionVar(decl map[string]ast.Expr) (string, error) {
	e, ok := decl["VersionVar"]
	if !ok {
		return endpointVersionVar, nil
	}
	v, err := stringLit(e)
	if err != nil || !versionVarRE.MatchString(v) {
		return "", fmt.Errorf("no readable VersionVar (got %q)", v)
	}
	return v, nil
}

// stringLit is the value of a string literal.
func stringLit(e ast.Expr) (string, error) {
	l, ok := e.(*ast.BasicLit)
	if !ok || l.Kind != token.STRING {
		return "", errors.New("not a string literal")
	}
	return strconv.Unquote(l.Value)
}

// stringList is the values of a composite literal of string literals, at least one.
func stringList(e ast.Expr) ([]string, error) {
	c, ok := e.(*ast.CompositeLit)
	if !ok || len(c.Elts) == 0 {
		return nil, errors.New("not a list of strings")
	}
	var out []string
	for _, el := range c.Elts {
		s, err := stringLit(el)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}
