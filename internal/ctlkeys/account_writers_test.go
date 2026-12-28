package ctlkeys

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// accountHolders are the functions that hold the key directory lock for a write of the account record, with
// WriteAccount or, for a policy apply, ApplyHold.
var accountHolders = []string{
	"internal/apply.RevokeUsers",               // delete, reissue, revoke
	"internal/policy/engine.createEndpoint",    // endpoint create under a policy
	"internal/policy/engine.deleteEndpoint",    // endpoint delete under a policy
	"internal/policy/engine.revokeWrite",       // endpoint reissue under a policy, and the earlier keys of a delete
	"internal/policy/engine.Session.run",       // apply, apply --finish, and the revocation of their probes
	"scripts/policymigrate.Migration.StepKeys", // the migration's write of the scoped keys
}

// accountCalls is every call that pushes the account record, or reaches a push, as "function call", with where the
// lock is held. A call that is not listed here is a new writer: put it under one of accountHolders, then list it.
var accountCalls = map[string]string{
	"cmd/mashctl.policyDeleteRun DeleteEndpoint":                       "the engine's write function: deleteEndpoint",
	"internal/policy/engine.deleteEndpoint DeleteEndpoint":             "deleteEndpoint",
	"internal/apply.pushAndCheck Push":                                 "its caller's",
	"internal/apply.revokeHeld pushAndCheck":                           "RevokeUsers",
	"internal/apply.RevokeUsers revokeHeld":                            "RevokeUsers",
	"internal/enroll.Reissue Revoke":                                   "a callback: RevokeUsers",
	"internal/enroll.Reissue RevokeRecording":                          "a callback: revokeWrite",
	"internal/policy/engine.createEndpoint WriteEndpoint":              "createEndpoint",
	"internal/policy/engine.Session.Apply policyapply.Apply":           "Session.run",
	"internal/policy/engine.Session.Finish policyapply.Finish":         "Session.run",
	"internal/policy/engine.Session.run revokeAfterGate":               "Session.run",
	"internal/policy/engine.revokeAfterGate RevokeMinted":              "Session.run",
	"internal/policy/engine.heldRevoker.Revoke Revoke":                 "Session.run",
	"internal/policyapply.RevokeMinted RevokeProbes":                   "its caller's",
	"internal/policyapply.RevokeProbes Revoke":                         "its caller's",
	"internal/policyapply.writeAccount Push":                           "its caller's",
	"internal/policyapply.WriteEndpoint writeEndpointOnce":             "its caller's",
	"internal/policyapply.writeEndpointOnce writeAccount":              "its caller's",
	"internal/policyapply.DeleteEndpoint deleteEndpointOnce":           "its caller's",
	"internal/policyapply.deleteEndpointOnce writeAccount":             "its caller's",
	"internal/policyapply.NATSCluster.Push Push":                       "its caller's",
	"internal/policyapply.pushed Push":                                 "run's LockAccount: Session.run",
	"internal/policyserve.Issuer.Revoke Push":                          "its caller's",
	"scripts/policymigrate.liveAccount.Write Push":                     "its caller's",
	"scripts/policymigrate.Migration.stepKeys Acct.Write":              "StepKeys",
	"scripts/policymigrate.Migration.StepKeys stepKeys":                "StepKeys",
	"internal/policy/engine.revokeWrite RevokeEndpointUsers":           "revokeWrite",
	"internal/policyapply.RevokeEndpointUsers revokeEndpointUsersOnce": "its caller's",
	"internal/policyapply.revokeEndpointUsersOnce writeAccount":        "its caller's",
}

// accountCall names a call that accountCalls must list, or "".
func accountCall(c *ast.CallExpr) string {
	var name, recv string
	switch f := c.Fun.(type) {
	case *ast.Ident:
		name = f.Name
	case *ast.SelectorExpr:
		name, recv = f.Sel.Name, types.ExprString(f.X)
	}
	switch name {
	case "Push", "pushAndCheck", "WriteEndpoint", "DeleteEndpoint", "RevokeEndpointUsers", "RevokeProbes", "RevokeMinted",
		"revokeAfterGate", "revokeHeld", "stepKeys", "writeAccount", "writeEndpointOnce", "deleteEndpointOnce",
		"revokeEndpointUsersOnce", "RevokeRecording":
		return name
	case "Apply", "Finish", "Run", "RunOrdered":
		if recv == "policyapply" {
			return recv + "." + name
		}
	case "Write":
		if strings.HasSuffix(recv, ".Acct") {
			return "Acct.Write"
		}
	case "Revoke": // Revoke(ctx, keys) is a Revoker, enroll's takes the name lock too; a jwt revocation list takes no context
		if len(c.Args) >= 2 && types.ExprString(c.Args[0]) == "ctx" {
			return name
		}
	}
	return ""
}

// No writer of the account record goes around the key directory lock, and a function that takes it with WriteAccount
// writes only inside the callback. The test reads the source, every build tag.
func TestAccountWritersAreListed(t *testing.T) {
	found, holds := map[string]bool{}, map[string]bool{}
	fset := token.NewFileSet()
	sawMash := false
	for _, top := range []string{".", "cmd", "example", "internal", "scripts"} { // of ".", the files of package mash only
		err := filepath.WalkDir(filepath.Join("..", "..", top), func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() && top == "." && path != filepath.Join("..", "..") {
				return fs.SkipDir
			}
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			dir := strings.TrimPrefix(filepath.ToSlash(filepath.Dir(path)), "../../")
			if top == "." {
				dir, sawMash = "mash", true // the package at the module root
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				name := dir + "." + fn.Name.Name
				if fn.Recv != nil {
					recv := strings.TrimPrefix(types.ExprString(fn.Recv.List[0].Type), "*")
					name = dir + "." + recv + "." + fn.Name.Name
				}
				var writes, callbacks []ast.Expr
				ast.Inspect(fn, func(n ast.Node) bool {
					c, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if s, ok := c.Fun.(*ast.SelectorExpr); ok && (s.Sel.Name == "WriteAccount" || s.Sel.Name == "ApplyHold") {
						holds[name] = true
						if s.Sel.Name == "WriteAccount" {
							callbacks = append(callbacks, c.Args[len(c.Args)-1])
						}
					}
					if call := accountCall(c); call != "" {
						found[name+" "+call] = true
						writes = append(writes, c)
					}
					return true
				})
				for _, w := range writes {
					if len(callbacks) > 0 && !slices.ContainsFunc(callbacks, func(cb ast.Expr) bool { return cb.Pos() <= w.Pos() && w.End() <= cb.End() }) {
						t.Errorf("%s: %s writes the account record outside its WriteAccount callback", fset.Position(w.Pos()), name)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !sawMash {
		t.Fatal("no source file of package mash was read at the module root")
	}
	for call := range found {
		if _, ok := accountCalls[call]; !ok {
			t.Errorf("not listed: %q writes the account record; take the lock with WriteAccount and list it", call)
		}
	}
	for call := range accountCalls {
		if !found[call] {
			t.Errorf("listed and gone: %q", call)
		}
	}
	for _, h := range accountHolders {
		if !holds[h] {
			t.Errorf("%s does not take the key directory lock with WriteAccount or ApplyHold", h)
		}
	}
	for h := range holds {
		if !slices.Contains(accountHolders, h) && !strings.HasPrefix(h, "internal/ctlkeys.") {
			t.Errorf("%s takes the account lock and is not in accountHolders", h)
		}
	}
}
