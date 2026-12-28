package endpoint

import (
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The core names nothing of Claude Code (ADR 0302): not its hooks, its files, its wake-ups or its session identity, and
// it reads no environment variable. This test reads the core's sources, tests apart, whatever their build tags:
//
//   - they import neither the files a hook reads nor the agent host;
//   - they call nothing of the standard library or of x/sys/unix that reads the environment;
//   - they use nothing declared in delivery's claude_*.go files (a method declared there is judged by its type, in
//     TestCoreHoldsDeliveryStateAsOpaque, as another type's method may have the same name);
//   - every identifier and every string literal (struct tags too) with a word of those notions (coreAgentWord) is one of
//     coreNames, listed one by one with why it stays (ADR 0315). A listed name that is gone fails the test.
//
// Comments and file names are not judged: they are prose about what the core does, not names a program depends on.
// What the core imports may read the environment: this judges the core's own code.
//
// It guards against accident, not against someone working around it. It does not look for names spelled with Go escapes
// in literals, for what a cgo-only file selects, for types derived from delivery's types, or for a dot-import of delivery.

// coreForbiddenImports are the packages of this module that are about one agent's session.
var coreForbiddenImports = []string{
	"github.com/bogworks/mash/internal/claudesettings",
	"github.com/bogworks/mash/internal/host",
	"github.com/bogworks/mash/internal/spool",
}

// coreAgentWord finds a name or string that may be about Claude Code. It is wider than the rule, so that a new one is
// looked at; what it finds is allowed only by name, in coreNames.
var coreAgentWord = regexp.MustCompile(`(?i)claude|anthropic|hook|wake|waking|session|spool|launch|channel|transcript|posttool|userprompt|settings\.(local\.)?json`)

// coreEnvReads are the ways of the standard library and of x/sys/unix to read the environment, by import path.
var coreEnvReads = map[string][]string{
	"os":                    {"Getenv", "LookupEnv", "Environ", "ExpandEnv", "UserHomeDir", "UserConfigDir", "UserCacheDir", "TempDir"},
	"syscall":               {"Getenv", "Environ"},
	"golang.org/x/sys/unix": {"Getenv", "Environ"},
}

const (
	whyWaking   = "the count of unread mail that wakes, kept by the core and written into the lease (ADR 0315)"
	whyLease    = "a field of the stored lease, which other processes and versions read"
	whyIdent    = "who the serving process is, passed in by the caller, so the lease can be taken over (ADR 0092)"
	whyLaunch   = "the launch token the caller read from its environment and passed in the config"
	whyDelivery = "a call into delivery's state or settings (ADR 0315)"
	whyRecord   = "drives delivery's record of the session state (ADR 0315)"
	whyStatus   = "the person's wake settings, by which the status note judges the waiting mail (ADR 0315)"
)

// coreNames are the identifiers and the string literals, as written in the source, that stay in the core.
var coreNames = map[string]string{
	// The count of waking mail.
	"waking":                                 whyWaking,
	"wakingTracker":                          whyWaking,
	"newWakingTracker":                       whyWaking,
	"wakingProbe":                            whyWaking,
	"wakingClock":                            whyWaking,
	"wakingCoalesce":                         whyWaking,
	"WakingWriteMin":                         whyWaking,
	"Waking":                                 whyWaking,
	"WakingCount":                            whyWaking,
	"wakes":                                  "whether a message is one that wakes, by its kind or because it answers what was asked",
	"Wakes":                                  "whether a kind of message wakes, and delivery's question of the core",
	"WakingPending":                          whyLease,
	"WakingPendingAt":                        whyLease,
	"`json:\"waking_pending,omitempty\"`":    whyLease,
	"`json:\"waking_pending_at,omitempty\"`": whyLease,
	"refusedHook":                            "a callback that only tests set, nothing of an agent's hooks; renaming it is left out of the message handler (ADR 0315)",
	"WakeCount":                              whyStatus,
	"WakeAge":                                whyStatus,
	`"message #%d to %s was sent, but not noted as asked (%v): a result that answers it will not wake this session"`: "tells the sender what a failed note costs",

	// The session that holds the name.
	"SessionIdent":                 whyIdent,
	"ParentSession":                whyIdent,
	"Session":                      whyIdent,
	"session":                      whyIdent,
	"sessionMu":                    whyIdent,
	"sessionIdent":                 whyIdent,
	"setSession":                   whyIdent,
	"SameSession":                  whyIdent,
	"sameSession":                  whyIdent,
	"OpenSession":                  "opens for the session whose name the caller takes (ADR 0092)",
	"OpenSessionWith":              "OpenSession with options",
	"`json:\"session,omitempty\"`": whyLease,
	`"%s from the same session's earlier serve %s (pid %s)"`:                                                "logs a takeover",
	`"mash: endpoint %s is already in use by another session (host %s, pid %s, since %s)"`:                  "says who holds the name",
	`"mash: lost the lease on %s to another session"`:                                                       "says that the name was taken",
	`"mash: %s signs as the session that holds its name, so it cannot take the name"`:                       "says why a name is not taken",
	`"lease: took %s from this session's earlier serve; reading mail in %d s, once that serve has stopped"`: "logs a takeover",
	`"lease: a newer session took %s (host %s, pid %s)"`:                                                    "logs a lost name",
	`"lease release: %v; the next session waits up to %s for it to expire"`:                                 "logs what a failed release costs",
	`"the inbox cannot be read any more: %v; no mail arrives until the session starts again"`:               "logs the end of the pull",
	`"kern.bootsessionuuid"`:       "the macOS boot identity, not an agent's session",
	`"empty kern.bootsessionuuid"`: "the macOS boot identity, not an agent's session",
	`"session"`:                    "a field of the service's info and endpoint metadata",
	"`json:\"session\"`":           "a field of the service's wire form",
	`"no reply from the session"`:  "the service's answer when a prompt gets no reply",
	`"nats: the connection is closed; restart this session"`: "logs that only a restart connects again (ADR 0321)",

	// The launch of the agent.
	"LaunchToken":                       whyLaunch,
	"AdoptLaunchInstance":               "lets a shell of the same launch act as the session that holds the name",
	"`json:\"launch_token,omitempty\"`": whyLease,
	`"mash: MASH_LAUNCH_TOKEN is set but the lease bucket can't be read: %w"`:                                  "an error naming the variable the person set; the core does not read it",
	`"mash: MASH_LAUNCH_TOKEN is set but %s's lease can't be read (is its serve running?): %w"`:                "an error naming the variable the person set; the core does not read it",
	`"mash: MASH_LAUNCH_TOKEN is set but %s's lease names no instance"`:                                        "an error naming the variable the person set; the core does not read it",
	`"mash: MASH_LAUNCH_TOKEN does not match the launch holding %s's lease: this shell is not that session's"`: "an error naming the variable the person set; the core does not read it",
	"SharedLaunchTokenWarning": "the core sees the shared token when it takes the lease; delivery has the text",

	// Delivery.
	"StopWake":          whyDelivery,
	"SpoolBatch":        whyDelivery,
	"spoolBatch":        "the step of the deliver loop that calls SpoolBatch and delivers what it gives back",
	"Hooked":            whyDelivery,
	"HoldsWithoutSpool": whyDelivery,
	"SpoolCheck":        "the deliver loop's tick for held mail",
	"SpoolDir":          "the state directory, where the core keeps its own records too",
	"SpoolDirOf":        "the same directory, for the relay counters",
	"LockSpool":         "the lock the hooks hold, taken to record which old refusals are told (ADR 0319)",
	"RecordHookState":   whyRecord,
	"recordHookState":   whyRecord,
	"recordHookStates":  whyRecord,
	"clearHookState":    whyRecord,
}

// goSources parses the .go files of dir that match pattern and are not tests, whatever their build tags.
func goSources(t *testing.T, fset *token.FileSet, dir, pattern string) []*ast.File {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatalf("no %s in %s", pattern, dir)
	}
	return files
}

func TestCoreKnowsNothingOfClaudeCode(t *testing.T) {
	fset := token.NewFileSet()
	claudeOnly := map[string]bool{} // the package-level names delivery's claude_*.go files declare
	for _, f := range goSources(t, fset, "../delivery", "claude_*.go") {
		for name := range f.Scope.Objects {
			claudeOnly[name] = true
		}
	}
	if len(claudeOnly) == 0 {
		t.Fatal("delivery's claude_*.go files declare nothing")
	}
	found := map[string]bool{}
	judge := func(pos token.Pos, s string) {
		if !coreAgentWord.MatchString(s) {
			return
		}
		found[s] = true
		if coreNames[s] == "" {
			t.Errorf("%s: the core names %s, which is not in coreNames", fset.Position(pos), s)
		}
	}
	for _, f := range goSources(t, fset, ".", "*.go") {
		imports := map[string]string{} // the name a file uses for a package -> its path
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			for _, no := range coreForbiddenImports {
				if path == no || strings.HasPrefix(path, no+"/") {
					t.Errorf("%s: the core imports %s", fset.Position(imp.Pos()), path)
				}
			}
			name := path[strings.LastIndex(path, "/")+1:]
			if imp.Name != nil {
				name = imp.Name.Name
				judge(imp.Name.Pos(), name)
			}
			if name == "." && coreEnvReads[path] != nil {
				t.Errorf("%s: the core dot-imports %s, which hides what it reads", fset.Position(imp.Pos()), path)
			}
			imports[name] = path
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ImportSpec:
				return false
			case *ast.SelectorExpr:
				pkg, ok := x.X.(*ast.Ident)
				if !ok {
					break
				}
				path := imports[pkg.Name]
				if slices.Contains(coreEnvReads[path], x.Sel.Name) {
					t.Errorf("%s: the core reads the environment (%s.%s)", fset.Position(x.Pos()), path, x.Sel.Name)
				}
				if path == "github.com/bogworks/mash/internal/delivery" && claudeOnly[x.Sel.Name] {
					t.Errorf("%s: the core uses delivery.%s, which is Claude Code's alone", fset.Position(x.Pos()), x.Sel.Name)
				}
			case *ast.Ident:
				judge(x.Pos(), x.Name)
			case *ast.BasicLit:
				if x.Kind == token.STRING {
					judge(x.Pos(), x.Value)
				}
			}
			return true
		})
	}
	for _, name := range slices.Sorted(maps.Keys(coreNames)) {
		if !found[name] {
			t.Errorf("coreNames lists %s, which the core no longer names: remove it", name)
		}
	}
}

// deliveryState is delivery's state: the core holds these values and passes them on, and reaches what is in them only
// through their methods (ADR 0315). delivery.Pending is not one of them: it is the core's own mail value too.
var deliveryState = map[string]bool{"DeliveryState": true, "Held": true, "Holding": true, "SpoolBind": true}

// claudeMethods are the methods delivery's claude_*.go files declare, each as "Type.Method".
func claudeMethods(t *testing.T) map[string]bool {
	t.Helper()
	methods := map[string]bool{}
	for _, f := range goSources(t, token.NewFileSet(), "../delivery", "claude_*.go") {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil {
				continue
			}
			recv := fn.Recv.List[0].Type
			if p, ok := recv.(*ast.StarExpr); ok {
				recv = p.X
			}
			switch x := recv.(type) { // a generic type's parameters are not part of its name
			case *ast.IndexExpr:
				recv = x.X
			case *ast.IndexListExpr:
				recv = x.X
			}
			methods[recv.(*ast.Ident).Name+"."+fn.Name.Name] = true
		}
	}
	return methods
}

// The core's sources, tests apart, are type-checked as built for each system mash runs on: none selects a field of
// delivery's state, and none writes a composite literal of it, but the Holding that hands delivery the state and the core.
// None selects a method that delivery's claude_*.go files declare.
func TestCoreHoldsDeliveryStateAsOpaque(t *testing.T) {
	claudeOnly := claudeMethods(t)
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			env := append(os.Environ(), "GOOS="+goos, "CGO_ENABLED=0")
			list := exec.Command("go", "list", "-export", "-deps", "-f", "{{.ImportPath}} {{.Export}}", ".")
			list.Env = env
			out, err := list.Output()
			if err != nil {
				t.Fatalf("go list: %v", err)
			}
			exports := map[string]string{}
			for _, line := range strings.Split(string(out), "\n") {
				if path, file, ok := strings.Cut(line, " "); ok {
					exports[path] = file
				}
			}
			fset := token.NewFileSet()
			ctx := build.Default
			ctx.GOOS, ctx.CgoEnabled = goos, false
			var files []*ast.File
			for _, f := range goSources(t, fset, ".", "*.go") {
				match, err := ctx.MatchFile(".", filepath.Base(fset.Position(f.Pos()).Filename))
				if err != nil {
					t.Fatal(err)
				}
				if match {
					files = append(files, f)
				}
			}
			conf := types.Config{Importer: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
				return os.Open(exports[path])
			})}
			info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
			if _, err := conf.Check("github.com/bogworks/mash/internal/endpoint", fset, files, info); err != nil {
				t.Fatalf("type check: %v", err)
			}
			// stateName is the name of t when it is delivery's state or a pointer to it, else "".
			stateName := func(t types.Type) string {
				if p, ok := t.Underlying().(*types.Pointer); ok {
					t = p.Elem()
				}
				n, ok := types.Unalias(t).(*types.Named)
				if !ok || n.Obj().Pkg() == nil || n.Obj().Pkg().Path() != "github.com/bogworks/mash/internal/delivery" || !deliveryState[n.Obj().Name()] {
					return ""
				}
				return n.Obj().Name()
			}
			for x, sel := range info.Selections {
				if sel.Kind() != types.FieldVal { // a method, called or taken as a value
					fn := sel.Obj().(*types.Func)
					recv := fn.Type().(*types.Signature).Recv().Type()
					if p, ok := recv.(*types.Pointer); ok {
						recv = p.Elem()
					}
					n, ok := types.Unalias(recv).(*types.Named)
					if ok && fn.Pkg() != nil && fn.Pkg().Path() == "github.com/bogworks/mash/internal/delivery" && claudeOnly[n.Obj().Name()+"."+fn.Name()] { // error.Error has no package
						t.Errorf("%s: the core uses delivery.%s.%s, which is Claude Code's alone", fset.Position(x.Pos()), n.Obj().Name(), fn.Name())
					}
					continue
				}
				typ := sel.Recv()
				for _, i := range sel.Index() { // through embedded fields too
					name := stateName(typ)
					if p, ok := typ.Underlying().(*types.Pointer); ok {
						typ = p.Elem()
					}
					field := typ.Underlying().(*types.Struct).Field(i)
					if name != "" {
						t.Errorf("%s: the core reaches the field %s of delivery.%s", fset.Position(x.Pos()), field.Name(), name)
					}
					typ = field.Type()
				}
			}
			for _, f := range files {
				ast.Inspect(f, func(n ast.Node) bool {
					if x, ok := n.(*ast.CompositeLit); ok {
						if name := stateName(info.Types[x].Type); name != "" && name != "Holding" {
							t.Errorf("%s: the core builds a delivery.%s", fset.Position(x.Pos()), name)
						}
					}
					return true
				})
			}
		})
	}
}
