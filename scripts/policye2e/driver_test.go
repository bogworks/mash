//go:build e2e

package policye2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policyserve"
)

// This is the policy driver of the end-to-end tests. There is no mashctl policy command yet (layer c), so the driver does
// what that command will do, with the same packages: check is listset.DecodeGroups, Lower and Compile; apply is
// policyapply.Apply over a KV ledger, the real signer (policyserve.Issuer) and the live prober and witnesses. It reads
// the same configuration as mashctl (the administrator's config directory) and runs on the host of the NATS server.

// defaultPolicyBucketPattern is the pattern mashctl uses when MASH_POLICY_BUCKET is not set; the driver reads the
// configured one the same way.
const defaultPolicyBucketPattern = "mash_{owner}_policy"

func policyBucketPattern() string {
	if v := os.Getenv(policyapply.PolicyBucketEnv); v != "" {
		return v
	}
	return defaultPolicyBucketPattern
}

type driver struct {
	cfg     config.Config
	ks      *ctlkeys.Authority
	trust   apply.Trust
	account string
	sys     *nats.Conn
	js      jetstream.JetStream // as the administrator
	adm     func()
	ledger  *policyapply.KVLedger
	rec     *policyapply.AdminIssueRecord
	iss     *policyserve.Issuer
	res     apply.NATS
	cl      policyapply.NATSCluster
	mint    *policyapply.ProbeMinter
	urls    map[string]string
	// wrapCluster, when set, wraps the cluster the apply gate reads (a test's injected fault).
	wrapCluster func(policyapply.Cluster) policyapply.Cluster
	tls         []nats.Option
	mu          sync.Mutex
}

// loadConfig reads the administrator's configuration as mashctl does.
func (d *deployment) loadConfig() (config.Config, error) {
	lookup := func(k string) (string, bool) {
		if k == "MASH_CONFIG_DIR" {
			return d.mash, true
		}
		if strings.HasPrefix(k, "MASH_") {
			return "", false
		}
		return os.LookupEnv(k)
	}
	c, err := config.Load(lookup, os.Getenv("HOME"))
	if errors.Is(err, config.ErrNoURL) || errors.Is(err, config.ErrNoOwner) || errors.Is(err, config.ErrGroupMissing) ||
		errors.Is(err, config.ErrSeveralEndpoints) {
		err = nil
	}
	if c.Source["endpoint"] == "installed creds" && errors.Is(err, config.ErrNoConfigDir) {
		err = nil
	}
	c.Owner, c.Group, c.Name = c.ExplicitOwner, "", ""
	if c.Owner == "" {
		c.Owner = "acme"
	}
	return c, err
}

func (d *deployment) driver(ctx context.Context, t *testing.T) *driver {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.drv != nil {
		return d.drv
	}
	v, err := d.openDriver(ctx)
	if err != nil {
		t.Fatalf("policy driver: %v", err)
	}
	d.drv = v
	d.later(v.close)
	return v
}

func (d *deployment) openDriver(ctx context.Context) (*driver, error) {
	c, err := d.loadConfig()
	if err != nil {
		return nil, err
	}
	v := &driver{cfg: c}
	keyDir, err := ctlkeys.DirFor(c, os.Getenv)
	if err != nil {
		return nil, err
	}
	if v.ks, err = ctlkeys.Open(keyDir, c.SigningKeyPub); err != nil {
		return nil, err
	}
	if _, v.account, err = v.ks.Account(); err != nil {
		return nil, err
	}
	if v.trust, err = apply.LoadTrust(v.ks); err != nil {
		return nil, err
	}
	v.tls = natsauth.TLSOptions(c.TLSCA, c.TLSCert, c.TLSKey)
	adm, _, closeAdmin, err := ctl.OpenAdminWith("policye2e", c, os.Getenv)
	if err != nil {
		return nil, err
	}
	v.adm = closeAdmin
	v.rec = policyapply.NewAdminIssueRecord(adm)

	sysRaw, err := config.ReadCredsFile(c.SysCreds)
	if err != nil {
		return nil, err
	}
	if v.sys, err = nats.Connect(c.URL, append(append([]nats.Option{}, v.tls...), natsauth.UserCredentialBytes(sysRaw), nats.Name("policye2e-sys"), nats.Timeout(5*time.Second))...); err != nil {
		return nil, err
	}
	v.res = apply.NATS{Conn: v.sys}
	v.cl = policyapply.NATSCluster{Conn: v.sys}

	infos, err := policyserve.ReadServers(ctx, v.sys, 1)
	if err != nil {
		return nil, err
	}
	infos, err = policyserve.ResolveURLs(infos, c.URL, 0)
	if err != nil {
		return nil, err
	}
	v.urls = policyserve.URLs(infos)

	// The policy bucket is made by operations; here the driver is operations.
	admRaw, err := config.ReadCredsFile(c.AdminCreds)
	if err != nil {
		return nil, err
	}
	anc, err := nats.Connect(c.URL, append(append([]nats.Option{}, v.tls...), natsauth.UserCredentialBytes(admRaw), nats.Name("policye2e-admin"), nats.Timeout(5*time.Second))...)
	if err != nil {
		return nil, err
	}
	prevClose := v.adm
	v.adm = func() { anc.Close(); prevClose() }
	js, err := jetstream.New(anc)
	if err != nil {
		return nil, err
	}
	v.js = js
	bucket, err := policyapply.PolicyBucket(policyBucketPattern(), c.Owner)
	if err != nil {
		return nil, err
	}
	if _, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket}); err != nil {
		return nil, fmt.Errorf("policy bucket %s: %w", bucket, err)
	}
	if v.ledger, err = policyapply.NewKVLedger(ctx, js, v.account, policyapply.KVLedgerOptions{Bucket: bucket}); err != nil {
		return nil, err
	}
	v.iss = &policyserve.Issuer{Keys: v.ks, Cluster: v.cl, Resolver: v.res, Account: v.account, Owner: c.Owner, Trust: v.trust}
	v.mint = &policyapply.ProbeMinter{Signer: policyserve.EndpointSigner{Keys: v.ks}, Account: v.account, Record: v.rec}
	return v, nil
}

func (v *driver) close() {
	if v.sys != nil {
		v.sys.Close()
	}
	if v.adm != nil {
		v.adm()
	}
}

// ---- policy documents ----

// ruleDoc is one rule of a group file.
func rule(from, to, effect string, verbs ...listset.Verb) listset.FileRule {
	return listset.FileRule{Verbs: verbs, From: from, To: to, Effect: listset.RuleEffect(effect)}
}

// groupDoc makes the group file (shape C). It carries no generation: the next one is the generation in force plus one.
func groupDoc(rules []listset.FileRule, exc []listset.FileException) []byte {
	if rules == nil {
		rules = []listset.FileRule{}
	}
	if exc == nil {
		exc = []listset.FileException{}
	}
	b, err := json.MarshalIndent(listset.GroupFile{Schema: listset.GroupsSchema, Owner: "acme", Rules: rules, Exceptions: exc}, "", "  ")
	if err != nil {
		panic(err)
	}
	return b
}

// check is the policy check of the file: strict decode, lowering over the owner's endpoints, and the compile with its own
// simulation of what the server will enforce. It needs no server.
func check(doc []byte) (*listset.ListSet, *listset.Compiled, error) {
	g, err := listset.DecodeGroups(doc)
	if err != nil {
		return nil, nil, err
	}
	ls, err := listset.Lower(g, acmeEndpoints)
	if err != nil {
		return nil, nil, err
	}
	c, err := listset.Compile(ls)
	if err != nil {
		return nil, nil, err
	}
	return &ls, c, nil
}

// ensure puts the policy with these rules and exceptions in force on the next generation, unless it is already in
// force. It fails the test unless the apply gate reports the generation applied on every server.
func (d *deployment) ensure(ctx context.Context, t *testing.T, rules []listset.FileRule, exc []listset.FileException) {
	t.Helper()
	v := d.driver(ctx, t)
	cur, err := v.ledger.InForce()
	if err != nil {
		t.Fatal(err)
	}
	doc := groupDoc(rules, exc)
	ls, c, err := check(doc)
	if err != nil {
		t.Fatalf("check refused the policy: %v", err)
	}
	_ = ls
	if cur.Generation > 0 && cur.Signed == listset.DigestCompiled(c) {
		step(t, "policy generation %d already says this; nothing to apply", cur.Generation)
		return
	}
	note("policy file for generation %d:\n```\n%s\n```", cur.Generation+1, doc)
	st, err := v.apply(ctx, doc)
	b, _ := json.Marshal(st)
	note("apply status: %s", b)
	if err != nil {
		t.Fatalf("apply generation %d: %v", cur.Generation+1, err)
	}
	if st.State != policyapply.StateApplied || !st.InForce {
		t.Fatalf("apply generation %d: state %s, failing %+v", cur.Generation+1, st.State, st.Failing)
	}
	step(t, "policy generation %d applied: every server holds it, removed reach refused, old connections closed", cur.Generation+1)
}

// apply is policyapply.Apply with the live parts, as mashctl policy apply will compose them.
func (v *driver) apply(ctx context.Context, doc []byte) (policyapply.Status, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	g, err := listset.DecodeGroups(doc)
	if err != nil {
		return policyapply.Status{}, err
	}
	ls, target, err := func() (listset.ListSet, *listset.Compiled, error) {
		l, err := listset.Lower(g, acmeEndpoints)
		if err != nil {
			return listset.ListSet{}, nil, err
		}
		c, err := listset.Compile(l)
		return l, c, err
	}()
	if err != nil {
		return policyapply.Status{}, err
	}
	var prev *listset.Compiled
	rec, err := v.ledger.InForce()
	if err != nil {
		return policyapply.Status{}, err
	}
	if rec.Generation > 0 {
		pls, ok, err := v.ledger.InForceListSet()
		if err != nil || !ok {
			return policyapply.Status{}, fmt.Errorf("the ledger's list set in force: %v", err)
		}
		if prev, err = listset.Compile(pls); err != nil {
			return policyapply.Status{}, err
		}
	}
	exp, err := policyapply.NewExpect(prev, target)
	if err != nil {
		return policyapply.Status{}, err
	}

	// Witnesses: connections the endpoints' own credentials open before the push; the servers must close those whose
	// template changes. The first policy changes every template, so every sender has one.
	var creds []policyapply.ProbeCred
	for _, e := range target.Endpoints {
		if prev == nil || slices.ContainsFunc(exp.Removed, func(r policyapply.RemovedReach) bool { return r.Sender == e.Sender }) {
			creds = append(creds, policyapply.ProbeCred{Sender: e.Sender, Name: e.Name})
		}
	}
	prober := &policyapply.LiveProber{URLs: v.urls, Mint: v.mint, Options: v.tls}
	wit := &policyapply.LiveWitnesses{Options: v.tls}
	defer wit.Close()
	if err := wit.Open(ctx, v.urls, v.mint, creds); err != nil {
		return policyapply.Status{}, fmt.Errorf("open witnesses: %w", err)
	}

	signers, err := v.ks.EndpointPublics()
	if err != nil {
		return policyapply.Status{}, err
	}
	want := map[string]string{}
	for _, e := range target.Endpoints {
		pub, ok := signers[e.Sender]
		if !ok {
			return policyapply.Status{}, fmt.Errorf("no per-endpoint key for %s: run the migration first", e.Sender)
		}
		want[e.Sender] = pub
	}
	v.iss.Ctx = ctx
	if err := v.iss.UsePartialFrom(v.ledger); err != nil {
		return policyapply.Status{}, err
	}
	var gateCluster policyapply.Cluster = v.cl
	if v.wrapCluster != nil {
		gateCluster = v.wrapCluster(gateCluster)
	}
	st, aerr := policyapply.Apply(ctx, policyapply.ApplyRequest{ListSet: ls, Received: doc}, policyapply.ApplyDeps{
		Ledger: v.ledger, Cluster: gateCluster, Prober: prober, Witnesses: wit, Signer: v.iss, Trust: v.trust,
		Account: v.account, Inventory: 1, Signers: want,
	})
	// The probes and witnesses are revoked when the gate ends, pass or fail.
	rctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if rerr := policyapply.RevokeMinted(rctx, v.iss, v.rec, time.Now(), prober, wit); rerr != nil && aerr == nil {
		aerr = fmt.Errorf("revoke the probes: %w", rerr)
	}
	return st, aerr
}

// ---- what the server sees ----

// connz lists the account's open connections.
func (d *deployment) connz(ctx context.Context, t *testing.T) []apply.ConnzConn {
	t.Helper()
	v := d.driver(ctx, t)
	cs, err := v.res.Connz(ctx, v.account, nil, 0)
	if err != nil {
		t.Fatalf("connz: %v", err)
	}
	var out []apply.ConnzConn
	for _, s := range cs {
		out = append(out, s.Conns...)
	}
	return out
}

func instanceOf(addr string) string { return addr[strings.LastIndex(addr, ".")+1:] }

// cidsOf are the connection ids of the endpoint's connections (by the user JWT's name claim).
func cidsOf(conns []apply.ConnzConn, addr string) []uint64 {
	var out []uint64
	for _, c := range conns {
		if c.UserName == addr {
			out = append(out, c.CID)
		}
	}
	slices.Sort(out)
	return out
}

// waitOnline waits until the server shows a connection of each endpoint.
func (d *deployment) waitOnline(ctx context.Context, t *testing.T, addrs ...string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		conns := d.connz(ctx, t)
		missing := ""
		for _, a := range addrs {
			if len(cidsOf(conns, a)) == 0 {
				missing = a
			}
		}
		if missing == "" {
			return
		}
		if time.Now().After(deadline) {
			var names []string
			for _, c := range conns {
				names = append(names, c.UserName)
			}
			d.mu.Lock()
			sp := d.serves[missing]
			d.mu.Unlock()
			diag := "no serve process was started"
			if sp != nil {
				diag = fmt.Sprintf("its serve process alive=%v, stderr: %s", sp.alive(), sp.stderr())
			}
			note("diagnosis: connections of the server are named %v; %s", names, diag)
			t.Fatalf("%s is not connected to the server (%s)", missing, diag)
		}
		time.Sleep(time.Second)
	}
}
