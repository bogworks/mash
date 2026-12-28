package storedmsg

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Why a connection can trust what arrives on it.
const (
	privateInboxes = "private inboxes"
	systemAccount  = "system account" // another account: an endpoint cannot send there
	probe          = "probe"          // it asks for nothing: it has no credentials, closes at once, or only publishes and listens
	callersOptions = "options of its callers"
)

// connections is every connection, as "function call", with the reason of each in the order of the source. One that signs in
// to the account of the endpoints takes PrivateInboxes: an endpoint can have the server deliver a stored message to any
// subject of that account.
var connections = map[string][]string{
	"cmd/mashctl.connectSys natsauth.Connect":          {systemAccount},
	"cmd/mashctl.dialAdmin natsauth.Connect":           {privateInboxes},
	"cmd/mashctl.doInit natsauth.Connect":              {probe, systemAccount},
	"cmd/mashctl.probe nats.Connect":                   {probe},
	"internal/ctl.OpenAdminWith natsauth.Connect":      {privateInboxes},
	"internal/endpoint.CheckServer connect":            {probe},
	"internal/endpoint.OpenClientWith connect":         {privateInboxes},
	"internal/endpoint.connect nats.Connect":           {callersOptions},
	"internal/natsauth.Connect nats.Connect":           {callersOptions, callersOptions},
	"internal/policy/engine.Session.open nats.Connect": {systemAccount, privateInboxes},
	"internal/policyapply.connectTo nats.Connect":      {probe},
	"scripts/policymigrate.connectSys nats.Connect":    {systemAccount},
	"scripts/signrecords.connectSys nats.Connect":      {systemAccount},
}

// Why a stored read outside this package may stay.
const (
	throughStoredmsg = "this package makes the request or checks the entry"
	lease            = "a lease or a lock: a forged one can refuse service, not change who a sender is"
	mail             = "the endpoint asks for its own mail; what arrives goes through this package"
	permission       = "a permission, not a read"
	policy           = "the policy, which no release turns on"
	testsOnly        = "only tests call it"
	archive          = "a tar archive"
	judged           = "no read: the endpoint's Receiver hands out mail that it has checked through this package"
)

// reads is every read of something stored outside this package, as "function call", with how many there are and why they may
// stay. A new read of mail, the directory, the issue record or the retired names goes through this package instead: an
// endpoint can store an entry with any content, and only the checks here tell it from one of the administrator's.
var reads = map[string]struct {
	n   int
	why string
}{
	"internal/admin.Admin.FirstIssuedByKey a.stored(store.IssuedBucket).History": {1, throughStoredmsg},
	"internal/admin.Admin.lockNamed kv.Get":                                      {1, lease},
	"internal/admin.clearLease lease.Get":                                        {1, lease},
	"internal/admin.streamLock.check l.kv.Get":                                   {1, lease},
	"internal/admin.streamLock.refreshOnce l.kv.Get":                             {1, lease},
	"internal/admin.Admin.readRecord DIRECT.GET":                                 {1, throughStoredmsg},
	"internal/admin.fixedPub CONSUMER.MSG.NEXT":                                  {1, permission},
	"internal/admin.fixedPub DIRECT.GET":                                         {4, permission},
	"internal/endpoint.Endpoint.directGetKVAt DIRECT.GET":                        {1, lease},
	"internal/endpoint.Endpoint.init e.directGetKV":                              {1, lease},
	"internal/endpoint.Endpoint.init e.directGetKVRev":                           {1, lease},
	"internal/endpoint.Endpoint.ownLease e.directGetKV":                          {1, lease},
	"internal/endpoint.Endpoint.dropOwnLease kv.Get":                             {1, lease},
	"internal/endpoint.Endpoint.readKey kv.Get":                                  {1, lease},
	"internal/endpoint.Endpoint.refreshKey kv.Get":                               {2, lease},
	"internal/endpoint.Endpoint.releaseKey e.leaseKV.Get":                        {1, lease},
	"internal/endpoint.Endpoint.takeLease kv.Get":                                {1, lease},
	"internal/endpoint.Endpoint.watchLease kv.Get":                               {1, lease},
	"internal/endpoint.Endpoint.directoryEntry DIRECT.GET":                       {1, throughStoredmsg},
	"internal/endpoint.inboxPull.ask CONSUMER.MSG.NEXT":                          {1, mail},
	"mash.Endpoint.fetch c.r.Fetch":                                              {1, judged},
	"mash.Endpoint.receive c.r.Next":                                             {1, judged},
	"internal/listset.fixedPub CONSUMER.MSG.NEXT":                                {1, permission},
	"internal/listset.fixedPub DIRECT.GET":                                       {4, permission},
	"internal/policyapply.KVLedger.checkLease l.kv.Get":                          {1, policy},
	"internal/policyapply.KVLedger.read l.kv.Get":                                {1, policy},
	"internal/policyapply.KVLedger.readPendingJWT l.kv.Get":                      {1, policy},
	"internal/policyapply.KVLedger.tryAcquire l.kv.Get":                          {1, policy},
	"internal/policyview.readAddresses DIRECT.GET":                               {1, throughStoredmsg},
	"internal/policyview.readAddresses kv.Keys":                                  {1, policy},
	"internal/store.GetRecord kv.Get":                                            {1, testsOnly},
	"scripts/scrubcheck.scanTar tr.Next":                                         {1, archive},
}

// proofTools are the programs that build their own server for a test, a measurement or a proof.
var proofTools = []string{"internal/testenv", "internal/natsfixture", "scripts/dirbench", "scripts/liveat", "scripts/ownerproof",
	"scripts/policymigrate/live", "scripts/releasecheck", "scripts/replayproof", "scripts/storedmail", "scripts/upgradeproof"}

// storedRead says whether a call of name reads something stored through the client library. The names are those of its key-value
// bucket, stream and consumer; a name that others have too counts only with the arguments that these take.
func storedRead(pkg, name string, args int) bool {
	switch name {
	case "Get", "History", "Watch": // of a bucket: a context and a key
		return pkg == "" && args >= 2
	case "Keys": // of a bucket: a context
		return pkg == "" && args >= 1
	case "Next": // of a consumer or its messages
		return pkg == ""
	case "GetRevision", "WatchAll", "WatchFiltered", "ListKeys", "ListKeysFiltered", "GetMsg", "GetLastMsg", "GetLastMsgForSubject",
		"Fetch", "FetchBytes", "FetchNoWait", "FetchBatch", "Consume", "Messages", "PullSubscribe",
		"JetStream",                     // the library's older interface, which mash does not use
		"directGetKV", "directGetKVRev": // of the endpoint, for the leases
		return pkg == ""
	case "GetRecord":
		return pkg == "store"
	}
	return false
}

// Every connection keeps its reply subjects to itself, and everything stored is read in this package. The test reads the
// source, every build tag.
func TestOnePointForConnectionsAndForStoredReads(t *testing.T) {
	foundConns, foundReads, private := map[string]int{}, map[string]int{}, map[string]int{}
	fset := token.NewFileSet()
	for _, top := range []string{".", "cmd", "example", "internal", "scripts"} { // of ".", the files of package mash only
		err := filepath.WalkDir(filepath.Join("..", "..", top), func(file string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			dir := strings.TrimPrefix(filepath.ToSlash(file), "../../")
			if d.IsDir() {
				if slices.Contains(proofTools, dir) || top == "." && file != filepath.Join("..", "..") {
					return fs.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
				return nil
			}
			if dir = path.Dir(dir); dir == "." {
				dir = "mash" // the package at the module root
			}
			src, err := parser.ParseFile(fset, file, nil, 0)
			if err != nil {
				return err
			}
			// packages is what the names of the imports stand for: the last part of the path, whatever the file calls it.
			packages := map[string]string{}
			for _, i := range src.Imports {
				p, _ := strconv.Unquote(i.Path.Value)
				last := strings.TrimSuffix(path.Base(p), ".go") // nats.go is package nats
				if i.Name == nil {
					packages[last] = last
				} else {
					packages[i.Name.Name] = last
				}
			}
			for _, decl := range src.Decls {
				name := dir + ".var"
				if fn, ok := decl.(*ast.FuncDecl); ok {
					name = dir + "." + fn.Name.Name
					if fn.Recv != nil {
						name = dir + "." + strings.TrimPrefix(types.ExprString(fn.Recv.List[0].Type), "*") + "." + fn.Name.Name
					}
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.SelectorExpr: // also a function that is only passed on
						if x, ok := n.X.(*ast.Ident); ok && n.Sel.Name == "Connect" && (packages[x.Name] == "nats" || packages[x.Name] == "natsauth") {
							foundConns[name+" "+packages[x.Name]+".Connect"]++
						}
					case *ast.CallExpr:
						if f, ok := n.Fun.(*ast.Ident); ok && f.Name == "connect" && dir == "internal/endpoint" {
							foundConns[name+" connect"]++ // nats.Connect with a deadline
						}
						f, ok := n.Fun.(*ast.SelectorExpr)
						if !ok {
							break
						}
						pkg := ""
						if x, ok := f.X.(*ast.Ident); ok {
							pkg = packages[x.Name]
						}
						if pkg == "storedmsg" && f.Sel.Name == "PrivateInboxes" {
							private[name]++
						}
						if dir != "internal/storedmsg" && storedRead(pkg, f.Sel.Name, len(n.Args)) {
							foundReads[name+" "+types.ExprString(f)]++
						}
					case *ast.BasicLit: // a request to the server's own interface, or a permission for one
						if dir == "internal/storedmsg" {
							break
						}
						for _, s := range []string{"DIRECT.GET", "STREAM.MSG.GET", "CONSUMER.MSG.NEXT"} {
							if strings.Contains(n.Value, s) {
								foundReads[name+" "+s]++
							}
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for c, n := range foundConns {
		why := connections[c]
		if len(why) != n {
			t.Errorf("%q connects %d times and %d are listed; a connection that signs in to the account of the endpoints takes storedmsg.PrivateInboxes", c, n, len(why))
		}
		fn, _, _ := strings.Cut(c, " ")
		want := 0
		for _, w := range why {
			if w == privateInboxes {
				want++
			}
		}
		if private[fn] < want {
			t.Errorf("%s connects without storedmsg.PrivateInboxes", fn)
		}
	}
	for r, n := range foundReads {
		if l := reads[r]; l.n != n {
			t.Errorf("%q reads something stored %d times and %d are listed; mail, the directory, the issue record and the retired names are read through internal/storedmsg", r, n, l.n)
		}
	}
	for c := range connections {
		if foundConns[c] == 0 {
			t.Errorf("listed and gone: %q", c)
		}
	}
	for r := range reads {
		if foundReads[r] == 0 {
			t.Errorf("listed and gone: %q", r)
		}
	}
}
