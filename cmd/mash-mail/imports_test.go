package main

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

const module = "github.com/bogworks/mash"

// inModule is the folder of an import path of mash, "." for the package at the module root; false for another module's.
func inModule(path string) (string, bool) {
	if path == module {
		return ".", true
	}
	return strings.CutPrefix(path, module+"/")
}

// What the adapter, and only the adapter, may import from mash. The contract
// names the first three. The next three are mash's own send words (the kind
// check, the retagging of a short reply, the receipt line), which the contract
// asks to be reused and not reworded. internal/sap gives the dotted form of a relay
// origin, as mash read shows it; internal/cliframe is the type of mash's own
// errors, whose hint is shown on a line of its own. Package mash, at the
// module root ("." here), and internal/mashdoor are how the mailbox is opened (ADR 0308).
var adapterMay = map[string]bool{
	"internal/endpoint":     true,
	"internal/config":       true,
	"internal/render":       true,
	"internal/kind":         true,
	"internal/cmdcore":      true,
	"internal/cmdcore/cmds": true,
	"internal/mailmode":     true,
	"internal/cliframe":     true,
	"internal/sap":          true,
	".":                     true,
	"internal/mashdoor":     true,
}

// imports lists the import paths of each non-test Go file of dir.
func imports(t *testing.T, dir string) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no Go files in %s: %v", dir, err)
	}
	out := map[string][]string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range src.Imports {
			out[filepath.Base(f)] = append(out[filepath.Base(f)], strings.Trim(im.Path.Value, `"`))
		}
	}
	return out
}

func TestImportBoundary(t *testing.T) {
	for _, dir := range []string{".", "../../internal/mailmode"} {
		for file, paths := range imports(t, dir) {
			for _, p := range paths {
				if strings.Contains(p, "nats-io") || strings.Contains(p, "nats.go") {
					t.Errorf("%s/%s imports a NATS package: %s", dir, file, p)
				}
				mash, ok := inModule(p)
				switch {
				case !ok:
				case dir != "." && file != "":
					t.Errorf("%s/%s imports mash (%s): the interactive part knows only its Mailbox", dir, file, mash)
				case file != "adapter.go" && mash != "internal/mailmode":
					t.Errorf("%s imports %s: only adapter.go touches mash", file, mash)
				case !adapterMay[mash]:
					t.Errorf("%s imports %s, which is not allowed", file, mash)
				}
			}
		}
	}
}

func TestAdapterImportsTheEndpointLibrary(t *testing.T) {
	got := map[string]bool{}
	for _, p := range imports(t, ".")["adapter.go"] {
		dir, _ := inModule(p)
		got[dir] = true
	}
	// mashdoor.Open is nil unless package mash is imported too, and a call of it then panics.
	for _, want := range []string{"internal/endpoint", "internal/config", "internal/render", ".", "internal/mashdoor"} {
		if !got[want] {
			t.Errorf("adapter.go does not import %s", want)
		}
	}
}

func TestHelpSaysItIsABasicDiagnosticTool(t *testing.T) {
	var out, errb strings.Builder
	if code := run([]string{"--help"}, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out.String(), "a basic diagnostic tool") {
		t.Errorf("help: %q", out.String())
	}
	for _, l := range strings.Split(out.String(), "\n") {
		if len(l) > 80 {
			t.Errorf("help line over 80: %q", l)
		}
	}
	if code := run([]string{"x"}, strings.NewReader(""), &out, &errb); code != 2 {
		t.Errorf("exit %d for an argument", code)
	}
}
