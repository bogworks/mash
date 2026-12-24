package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/store"
)

type fakeKeys struct{ made map[string]nkeys.KeyPair }

func (k *fakeKeys) EndpointKey(sender string, create bool) (nkeys.KeyPair, error) {
	if kp, ok := k.made[sender]; ok {
		return fresh(kp), nil
	}
	if !create {
		return nil, fmt.Errorf("%w %q", ctlkeys.ErrNoEndpointKey, sender)
	}
	kp, _ := nkeys.CreateAccount()
	if k.made == nil {
		k.made = map[string]nkeys.KeyPair{}
	}
	k.made[sender] = kp
	return fresh(kp), nil
}

func (k *fakeKeys) WriteAccount(_ time.Duration, write func() error) error { return write() }

// fresh is a copy of kp that the caller may wipe.
func fresh(kp nkeys.KeyPair) nkeys.KeyPair {
	seed, _ := kp.Seed()
	out, _ := nkeys.FromSeed(seed)
	return out
}

// fakeAdder answers AddEndpoint with done (the account already carries the key, tok is the record the servers agree
// on), or, when done is false, with a new signed record tok to push, built from the record from.
type fakeAdder struct {
	calls     int
	tok, from string
	done      bool
	err       error // what AddEndpoint fails with
}

func (f *fakeAdder) SignedFrom() string {
	if f.done {
		return f.tok
	}
	return f.from
}
func (f *fakeAdder) AppliedNow(context.Context) (string, error) { return f.SignedFrom(), nil }
func (f *fakeAdder) ReadBeforePush(context.Context, string) (string, string, error) {
	return f.SignedFrom(), "", nil
}
func (f *fakeAdder) LostRevocation(context.Context, string) (string, error) { return "", nil }
func (f *fakeAdder) AddEndpoint(context.Context, listset.EndpointTemplate) (string, bool, error) {
	f.calls++
	return f.tok, f.done, f.err
}

// fakeCluster is a cluster of named servers. Each holds a record it applies; a name in notLoaded has not loaded the
// account and shows only the record stored for it.
type fakeCluster struct {
	names     []string
	applied   map[string]string
	stored    map[string]string
	notLoaded map[string]bool
	pushes    int
	pushErr   error // returned by Push when set
}

func newFakeCluster(tok string, names ...string) *fakeCluster {
	c := &fakeCluster{names: names, applied: map[string]string{}, stored: map[string]string{}, notLoaded: map[string]bool{}}
	for _, n := range names {
		c.applied[n], c.stored[n] = tok, tok
	}
	return c
}

func (c *fakeCluster) Servers(context.Context) (apply.ServerSet, error) {
	set := apply.ServerSet{Names: slices.Clone(c.names), Expected: len(c.names)}
	for _, n := range c.names {
		set.Servers = append(set.Servers, apply.ServerRef{ID: n, Name: n})
	}
	return set, nil
}
func (c *fakeCluster) AccountJWTs(context.Context, string) (map[string]string, error) {
	return maps.Clone(c.stored), nil
}
func (c *fakeCluster) AppliedAll(context.Context, string) (map[string]apply.Applied, error) {
	out := map[string]apply.Applied{}
	for _, n := range c.names {
		out[n] = apply.Applied{Name: n, JWT: c.applied[n], NotLoaded: c.notLoaded[n]}
	}
	return out, nil
}
func (c *fakeCluster) LookupAll(context.Context, string, int) ([]string, error) {
	var out []string
	for _, n := range c.names {
		out = append(out, c.stored[n])
	}
	return out, nil
}
func (c *fakeCluster) Push(_ context.Context, tok string, _ []string) ([]apply.ServerAck, error) {
	c.pushes++
	if c.pushErr != nil {
		return nil, c.pushErr
	}
	var acks []apply.ServerAck
	for _, n := range c.names {
		c.applied[n], c.stored[n] = tok, tok
		acks = append(acks, apply.ServerAck{Server: n, ID: n, Code: 200})
	}
	return acks, nil
}

// lockLedger records the lock state and the replacements of the ledger it wraps.
type lockLedger struct {
	policyapply.ReceivedLedger
	locked     bool
	locks      int
	replaced   int
	replaceErr error // returned by ReplaceInForce when set
}

func (l *lockLedger) Lock(ctx context.Context) (func(), error) {
	unlock, err := l.ReceivedLedger.Lock(ctx)
	if err != nil {
		return nil, err
	}
	l.locked, l.locks = true, l.locks+1
	return func() { l.locked = false; unlock() }, nil
}

func (l *lockLedger) CheckLease(ctx context.Context) error {
	if !l.locked {
		return errors.New("CheckLease without the lock")
	}
	return l.ReceivedLedger.CheckLease(ctx)
}

func (l *lockLedger) ReplaceInForce(ctx context.Context, gen uint64, rec listset.Record, d policyapply.InForceDetail) error {
	if !l.locked {
		return errors.New("ReplaceInForce without the lock")
	}
	l.replaced++
	if l.replaceErr != nil {
		return l.replaceErr
	}
	return l.ReceivedLedger.ReplaceInForce(ctx, gen, rec, d)
}

type fakeIssued struct {
	recs   []store.Issued
	err    error
	absent bool // the bucket does not exist
	// damaged are the entries that cannot be used.
	damaged []error
}

func (f *fakeIssued) IssuedReadable(context.Context) ([]store.Issued, bool, []error, error) {
	return f.recs, !f.absent, f.damaged, f.err
}

func (f *fakeIssued) Issued(context.Context) ([]store.Issued, bool, error) {
	if f.absent {
		return nil, false, nil
	}
	if len(f.damaged) > 0 {
		return nil, true, f.damaged[0]
	}
	return f.recs, true, f.err
}

type createWorld struct {
	ledger *lockLedger
	rec    listset.Record
	ls     listset.ListSet
	rcv    []byte
	adder  *fakeAdder
	keys   *fakeKeys
	issued *fakeIssued
	cl     *fakeCluster
	op     nkeys.KeyPair
	acct   string
	agreed string // the account record the servers agree on at the start
	d      createDeps
}

// accountToken is an account record for w's account signed by w's operator, carrying a scoped key for each of pubs.
func (w *createWorld) accountToken(t *testing.T, revs int, pubs ...string) string {
	t.Helper()
	ac := jwt.NewAccountClaims(w.acct)
	for _, p := range pubs {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = p, "role."+p[:6]
		ac.SigningKeys.AddScopedSigner(sc)
	}
	for i := 0; i < revs; i++ {
		u, _ := nkeys.CreateUser()
		up, _ := u.PublicKey()
		ac.Revoke(up)
	}
	tok, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// keyedToken is an account record carrying, for each sender, the scoped key the key store holds for it (made when
// there is none), with the sender as its role.
func (w *createWorld) keyedToken(t *testing.T, senders ...string) string {
	t.Helper()
	ac := jwt.NewAccountClaims(w.acct)
	for _, s := range senders {
		kp, err := w.keys.EndpointKey(s, true)
		if err != nil {
			t.Fatal(err)
		}
		sc := jwt.NewUserScope()
		sc.Key, _ = kp.PublicKey()
		sc.Role = s
		ac.SigningKeys.AddScopedSigner(sc)
	}
	tok, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// commit makes tok the account record the ledger holds for the generation in force.
func (w *createWorld) commit(tok string) {
	w.ledger = &lockLedger{ReceivedLedger: policyapply.NewMemLedgerWith(w.rec, policyapply.InForceDetail{JWT: tok, ListSet: &w.ls, Received: w.rcv})}
	w.d.Ledger = w.ledger
}

func newCreateWorld(t *testing.T, withReceived bool) *createWorld {
	t.Helper()
	return newCreateWorldWith(t, withReceived, []string{"acme.dev.a", "acme.ops.b"}, "s1", "s2")
}

// newCreateWorldWith is newCreateWorld with the endpoints of the list set in force and the servers named.
func newCreateWorldWith(t *testing.T, withReceived bool, endpoints []string, servers ...string) *createWorld {
	t.Helper()
	gf := listset.GroupFile{Schema: listset.GroupsSchema, Owner: "acme",
		Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail}, From: "dev", To: "ops"}}, Exceptions: []listset.FileException{}}
	rcv, err := json.Marshal(gf)
	if err != nil {
		t.Fatal(err)
	}
	ls, err := listset.Lower(gf, endpoints)
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := listset.Accept(listset.Record{}, ls, rcv)
	if err != nil {
		t.Fatal(err)
	}
	d := policyapply.InForceDetail{ListSet: &ls}
	if withReceived {
		d.Received = rcv
	}
	op, _ := nkeys.CreateOperator()
	opPub, _ := op.PublicKey()
	acct, _ := nkeys.CreateAccount()
	acctPub, _ := acct.PublicKey()
	trust, err := apply.NewTrust(opPub, "")
	if err != nil {
		t.Fatal(err)
	}
	w := &createWorld{rec: rec, ls: ls, rcv: rcv, keys: &fakeKeys{}, issued: &fakeIssued{}, op: op, acct: acctPub}
	w.agreed = w.accountToken(t, 0)
	d.JWT = w.agreed
	w.ledger = &lockLedger{ReceivedLedger: policyapply.NewMemLedgerWith(rec, d)}
	w.adder = &fakeAdder{tok: w.agreed, from: w.agreed, done: true}
	w.cl = newFakeCluster(w.agreed, servers...)
	w.d = createDeps{Ledger: w.ledger, Keys: w.keys, Issued: w.issued, Adder: w.adder, Cluster: w.cl, Owner: "acme", Account: acctPub, Trust: trust,
		Servers: len(servers)}
	return w
}

func TestCreateEndpointRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("generation moved", func(t *testing.T) {
		w := newCreateWorld(t, true)
		_, err := createEndpoint(ctx, w.d, "acme.dev.c", w.rec.Generation+1, nil)
		var mv *CreateMovedError
		if !errors.As(err, &mv) || mv.Now != w.rec.Generation {
			t.Fatalf("err = %v", err)
		}
		if w.adder.calls != 0 {
			t.Error("the account was read")
		}
	})
	t.Run("pending generation", func(t *testing.T) {
		w := newCreateWorld(t, true)
		if err := w.ledger.SetPending(listset.Record{Generation: w.rec.Generation + 1}); err != nil {
			t.Fatal(err)
		}
		_, err := createEndpoint(ctx, w.d, "acme.dev.c", w.rec.Generation, nil)
		var pe *CreatePendingError
		if !errors.As(err, &pe) || pe.Generation != w.rec.Generation+1 {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no policy file in the ledger", func(t *testing.T) {
		w := newCreateWorld(t, false)
		_, err := createEndpoint(ctx, w.d, "acme.dev.c", w.rec.Generation, nil)
		if !errors.Is(err, policyapply.ErrNoReceivedInForce) || !strings.Contains(err.Error(), "apply the policy file again") {
			t.Fatalf("err = %v", err)
		}
		if _, ok := w.keys.made["acme.dev.c"]; ok {
			t.Error("a key was made")
		}
	})
}

func TestCreateEndpointReplacesRecordAtSameGeneration(t *testing.T) {
	w := newCreateWorld(t, true)
	// A fresh write: the record with the endpoint's key is pushed. s2 has not loaded the account, so it is proved by
	// the record it stores.
	old := w.agreed
	w.agreed = w.keyedToken(t, "acme.dev.c")
	w.adder.tok, w.adder.from, w.adder.done = w.agreed, old, false
	w.cl = newFakeCluster(old, "s1", "s2")
	w.cl.notLoaded["s2"] = true
	w.d.Cluster = w.cl
	provedAs := func(res CreateEndpointResult) {
		t.Helper()
		if !slices.Equal(res.ByApplied, []string{"s1"}) || !slices.Equal(res.ByStored, []string{"s2"}) {
			t.Errorf("proved by the applied record %q, by the stored one %q; want s1 and s2", res.ByApplied, res.ByStored)
		}
	}
	res, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Done || res.Generation != int(w.rec.Generation) || res.Proved != 2 || res.Servers != 2 {
		t.Errorf("result %+v", res)
	}
	provedAs(res)
	if w.cl.pushes != 1 {
		t.Errorf("%d pushes on a fresh write", w.cl.pushes)
	}
	rec, err := w.ledger.InForce()
	if err != nil {
		t.Fatal(err)
	}
	if rec.Generation != w.rec.Generation || rec.Received != w.rec.Received {
		t.Errorf("record %+v, was %+v", rec, w.rec)
	}
	ls, ok, _ := w.ledger.InForceListSet()
	if !ok || rec.Content != listset.DigestListSet(ls) || ls.Base != w.ls.Base {
		t.Errorf("content digest or base: ok %v base %d, was %d", ok, ls.Base, w.ls.Base)
	}
	c, err := listset.Compile(ls)
	if err != nil || rec.Signed != listset.DigestCompiled(c) || len(c.Endpoints) != 3 {
		t.Errorf("signed digest, err %v, %d endpoints", err, len(c.Endpoints))
	}
	if rec.Content == w.rec.Content || rec.Signed == w.rec.Signed {
		t.Error("the digests did not change")
	}
	if jwt, _ := w.ledger.InForceJWT(); jwt != w.agreed {
		t.Errorf("the JWT kept by the create is %q", jwt)
	}
	if got, _ := w.ledger.InForceReceived(); string(got) != string(w.rcv) {
		t.Error("the file in force changed")
	}
	kp, err := res.Scoped(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pub, _ := kp.PublicKey(); pub == "" || w.keys.made["acme.dev.c"] == nil {
		t.Error("no scoped key")
	}
	// The group dev is in a rule, so the only warning could be the size one: none on a small account.
	if len(res.Warnings) != 0 {
		t.Errorf("warnings %q", res.Warnings)
	}
	// Run again: the account carries the key and the template is in force, so nothing is pushed and the record is left
	// as it is.
	before, _ := w.ledger.InForce()
	w.adder.done = true
	again, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	provedAs(again)
	if !again.Done {
		t.Error("the rerun is not reported as done")
	}
	if w.cl.pushes != 1 {
		t.Errorf("the rerun pushed: %d pushes", w.cl.pushes)
	}
	if after, _ := w.ledger.InForce(); after != before {
		t.Error("the rerun changed the record")
	}
}

func TestCreateEndpointWarnsOfUncoveredGroup(t *testing.T) {
	w := newCreateWorld(t, true)
	res, err := createEndpoint(context.Background(), w.d, "acme.qa.c", w.rec.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"warning: group qa is in no rule: acme.qa.c can neither mail nor prompt, nor be mailed or prompted",
		`hint: to let it work, add to "rules" in the policy file: { "verbs": ["mail"], "from": "qa", "to": "dev" }`,
	}
	if strings.Join(res.Warnings, "\n") != strings.Join(want, "\n") {
		t.Errorf("warnings %q", res.Warnings)
	}
}

func TestCreateEndpointRefusesAChangedOtherTemplate(t *testing.T) {
	// A join never changes another template by itself. The refusal guards a list set in force that does not match the
	// file kept with it: the file here lets every group mail every group, the list set was lowered from a narrower one.
	old := listset.GroupFile{Schema: listset.GroupsSchema, Owner: "acme", Exceptions: []listset.FileException{},
		Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail}, From: "dev", To: "ops"}}}
	cur := listset.GroupFile{Schema: listset.GroupsSchema, Owner: "acme", Exceptions: []listset.FileException{},
		Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail}, From: "*", To: "*"}}}
	rcvOld, _ := json.Marshal(old)
	rcvCur, _ := json.Marshal(cur)
	ls, err := listset.Lower(old, []string{"acme.dev.a", "acme.ops.b"})
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := listset.Accept(listset.Record{}, ls, rcvOld)
	if err != nil {
		t.Fatal(err)
	}
	w := newCreateWorld(t, true)
	w.d.Ledger = policyapply.NewMemLedgerWith(rec, policyapply.InForceDetail{JWT: "j", ListSet: &ls, Received: rcvCur})
	_, err = createEndpoint(context.Background(), w.d, "acme.qa.c", rec.Generation, nil)
	var tc *listset.TemplateChangeError
	if !errors.As(err, &tc) || len(tc.Endpoints) == 0 {
		t.Fatalf("err = %v", err)
	}
	if w.adder.calls != 0 || len(w.keys.made) != 0 {
		t.Error("the account was read or a key was made")
	}
}

// A rerun after a crash between the proved write and ReplaceInForce: the servers already agree on a record that
// carries the endpoint's key, the ledger still holds the old JWT and a list set without the endpoint. The ledger
// must end with the servers' record, not the old one.
func TestCreateEndpointRerunStoresTheAgreedJWT(t *testing.T) {
	w := newCreateWorld(t, true)
	kp, err := w.keys.EndpointKey("acme.dev.c", true)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	kp.Wipe()
	tok := w.accountToken(t, 0, pub)
	w.adder.tok = tok
	w.cl = newFakeCluster(tok, "s1", "s2")
	w.d.Cluster = w.cl
	if old, _ := w.ledger.InForceJWT(); old != w.agreed {
		t.Fatalf("old JWT %q", old)
	}
	if _, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := w.ledger.InForceJWT()
	if got == w.agreed || got != tok {
		t.Fatalf("the ledger kept %q, not the servers' record", got)
	}
	c, err := jwt.DecodeAccountClaims(got)
	if err != nil || !c.SigningKeys.Contains(pub) {
		t.Fatalf("the stored JWT lacks the key (err %v)", err)
	}
}

// A rerun whose AddEndpoint reports done must still prove the agreed record on EVERY server: here two servers loaded
// the account and agree on a record that carries the key, and the third has not loaded it and stores the old record.
// The create is a partial write and issues no credential.
func TestCreateEndpointRerunProvesEveryServer(t *testing.T) {
	w := newCreateWorldWith(t, true, []string{"acme.dev.a", "acme.ops.b"}, "s1", "s2", "s3")
	kp, _ := w.keys.EndpointKey("acme.dev.c", true)
	pub, _ := kp.PublicKey()
	kp.Wipe()
	tok := w.accountToken(t, 0, pub)
	w.adder.tok = tok
	w.cl = newFakeCluster(tok, "s1", "s2", "s3")
	w.cl.notLoaded["s3"] = true
	w.cl.stored["s3"] = w.agreed // the old record, without the key
	w.d.Cluster = w.cl
	w.d.URLs = map[string]string{"s1": "tls://s1:4222", "s2": "tls://s2:4222", "s3": "tls://s3:4222"}
	finished := 0
	res, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, func(context.Context, CreateEndpointResult) error {
		finished++
		return nil
	})
	var pe *policyapply.PartialWriteError
	if !errors.As(err, &pe) || !slices.Equal(pe.Took, []string{"s1", "s2"}) || pe.NotTook["s3"] == "" {
		t.Fatalf("err = %v, %+v", err, pe)
	}
	if pe.URLs["s1"] != "tls://s1:4222" || pe.URLs["s3"] != "tls://s3:4222" {
		t.Errorf("URLs = %v", pe.URLs)
	}
	if finished != 0 {
		t.Error("a credential was issued after a partial proof")
	}
	if res.Scoped != nil {
		t.Error("a result with a signing key came back with the partial error")
	}
	if w.ledger.replaced != 0 {
		t.Error("the record in force was replaced")
	}
	// Once the third server stores the record too, the same run finishes, with all three proved.
	w.cl.stored["s3"] = tok
	res, err = createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, func(context.Context, CreateEndpointResult) error {
		finished++
		return nil
	})
	if err != nil || finished != 1 || res.Proved != 3 || res.Servers != 3 {
		t.Fatalf("err %v, finished %d, proved %d of %d", err, finished, res.Proved, res.Servers)
	}
}

// finish runs under the ledger lock, after the record in force is replaced, and not at all when the write failed.
func TestCreateEndpointFinishRunsUnderTheLock(t *testing.T) {
	w := newCreateWorld(t, true)
	calls := 0
	_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, func(_ context.Context, res CreateEndpointResult) error {
		calls++
		if !w.ledger.locked {
			t.Error("finish ran without the ledger lock")
		}
		if w.ledger.replaced != 1 {
			t.Errorf("finish ran before the record was replaced (%d replacements)", w.ledger.replaced)
		}
		if res.Scoped == nil {
			t.Error("no way to the scoped key")
		}
		return nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("err %v, calls %d", err, calls)
	}
	if w.ledger.locked {
		t.Error("the lock was not released")
	}

	t.Run("an error from finish", func(t *testing.T) {
		w := newCreateWorld(t, true)
		boom := errors.New("boom")
		_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, func(context.Context, CreateEndpointResult) error { return boom })
		var fe *CreateFinishError
		if !errors.As(err, &fe) || !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		if w.ledger.locked {
			t.Error("the lock was not released")
		}
	})
	t.Run("not called when the write failed", func(t *testing.T) {
		w := newCreateWorld(t, true)
		w.cl.notLoaded["s2"] = true
		w.cl.stored["s2"] = "an older record"
		w.adder.done = true
		called := false
		_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, func(context.Context, CreateEndpointResult) error { called = true; return nil })
		var pe *policyapply.PartialWriteError
		if !errors.As(err, &pe) {
			t.Fatalf("err = %v", err)
		}
		if called || w.ledger.replaced != 0 {
			t.Errorf("finish called %v, replacements %d", called, w.ledger.replaced)
		}
	})
	t.Run("not called when the policy moved", func(t *testing.T) {
		w := newCreateWorld(t, true)
		called := false
		_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation+1, func(context.Context, CreateEndpointResult) error { called = true; return nil })
		var mv *CreateMovedError
		if !errors.As(err, &mv) || called {
			t.Fatalf("err %v, called %v", err, called)
		}
	})
}

// The 10% warning, with a real account JWT, real limits and a real compiled list set.
func TestCreateWarningsAccountNearlyFull(t *testing.T) {
	var eps []string
	for i := 0; i < 30; i++ {
		eps = append(eps, fmt.Sprintf("acme.dev.e%02d", i))
	}
	eps = append(eps, "acme.ops.b")
	w := newCreateWorldWith(t, true, eps, "s1")
	gf, err := listset.DecodeGroups(w.rcv)
	if err != nil {
		t.Fatal(err)
	}
	next, err := listset.Compile(w.ls)
	if err != nil {
		t.Fatal(err)
	}
	acct := w.accountToken(t, 2)
	n := len(next.Endpoints)
	// the smallest limit that fits the endpoints and two more
	lo, hi := 1024, listset.DefaultMaxAccountJWT // the ceiling grows with the limit: search for the smallest that fits n+2
	for lo < hi {
		mid := (lo + hi) / 2
		es, err := listset.MeasureEndpoints(next, 2, mid)
		if err != nil {
			t.Fatal(err)
		}
		if es.Ceiling >= n+2 {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	limit := lo
	got := createWarnings(gf, eps, "acme.dev.e00", next, acct, "acme", []listset.ServerLimits{{Server: "s1", MaxAccountJWT: limit}})
	if len(got) != 1 || !strings.HasPrefix(got[0], "warning: the account that holds acme is ") || !strings.Contains(got[0], "% full: room for about ") {
		t.Fatalf("warnings %q", got)
	}
	// far below the ceiling (the default limit): no warning
	if got := createWarnings(gf, eps, "acme.dev.e00", next, acct, "acme", []listset.ServerLimits{{Server: "s1", MaxAccountJWT: listset.DefaultMaxAccountJWT}}); len(got) != 0 {
		t.Errorf("warnings on a roomy account: %q", got)
	}
	// no limit given: the default
	if got := createWarnings(gf, eps, "acme.dev.e00", next, acct, "acme", nil); len(got) != 0 {
		t.Errorf("warnings with the default limit: %q", got)
	}
}

// A rule for a group with no endpoint changes no template, so the apply that adds it is "unchanged". The create of the
// group's first endpoint must still be lowered from that file, not from the one before it.
func TestCreateEndpointLowersTheFileOfAnUnchangedApply(t *testing.T) {
	ctx := context.Background()
	endpoints := []string{"acme.dev.a", "acme.ops.b"}
	w := newCreateWorld(t, true)
	w.ledger.ReceivedLedger = policyapply.NewMemLedgerWith(w.rec, policyapply.InForceDetail{JWT: w.agreed, ListSet: &w.ls, Received: w.rcv})
	a, err := listset.DecodeGroups(w.rcv)
	if err != nil {
		t.Fatal(err)
	}
	b := a
	// prod may mail every group but not ops.
	b.Rules = append(slices.Clone(a.Rules),
		listset.FileRule{Verbs: []listset.Verb{listset.Mail}, From: "prod", To: "*"},
		listset.FileRule{Verbs: []listset.Verb{listset.Mail}, From: "prod", To: "ops", Effect: listset.Deny})
	rcvB, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	lsB, err := listset.Lower(b, endpoints)
	if err != nil {
		t.Fatal(err)
	}
	st, err := policyapply.Apply(ctx, policyapply.ApplyRequest{ListSet: lsB, Received: rcvB},
		policyapply.ApplyDeps{Ledger: w.ledger, Cluster: w.cl, Trust: w.d.Trust, Account: w.acct, Inventory: 2})
	if err != nil || st.State != policyapply.StateUnchanged || w.cl.pushes != 0 {
		t.Fatalf("apply of the second file: %+v, %v, %d pushes", st, err, w.cl.pushes)
	}
	// What policy show says of prod before the create is what the create then gives it (#2702).
	prodMail := func() (rules []listset.RuleView) {
		t.Helper()
		ls, _, _ := w.ledger.InForceListSet()
		c, err := listset.Compile(ls)
		if err != nil {
			t.Fatal(err)
		}
		v, err := listset.Show(ls, c, w.rec.Generation)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range v.Rules {
			if r.From == "acme.prod" && r.Verb == listset.Mail {
				rules = append(rules, r)
			}
		}
		return rules
	}
	shown := prodMail()
	if len(shown) != 2 {
		t.Errorf("rules of prod shown before the create: %+v, want the second file's two", shown)
	}
	if _, err := createEndpoint(ctx, w.d, "acme.prod.c", w.rec.Generation, nil); err != nil {
		t.Fatal(err)
	}
	template := func(ls listset.ListSet) listset.EndpointTemplate {
		t.Helper()
		c, err := listset.Compile(ls)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range c.Endpoints {
			if e.Sender == "acme.prod.c" {
				return e
			}
		}
		t.Fatal("no template for acme.prod.c")
		return listset.EndpointTemplate{}
	}
	if after := prodMail(); !reflect.DeepEqual(after, shown) {
		t.Errorf("rules of prod shown before the create: %+v; after it: %+v", shown, after)
	}
	got, _, _ := w.ledger.InForceListSet()
	want, err := listset.Lower(b, append(slices.Clone(endpoints), "acme.prod.c"))
	if err != nil {
		t.Fatal(err)
	}
	if g, x := template(got), template(want); !reflect.DeepEqual(g, x) {
		t.Errorf("template of acme.prod.c lacks the second file's rules:\n got %+v\nwant %+v", g, x)
	}
}

// An endpoint in force has its key: a create never makes a second one beside the committed signer.
func TestCreateEndpointInForceWantsItsCommittedKey(t *testing.T) {
	const sender = "acme.dev.a"
	for _, tc := range []struct {
		name             string
		local, refused   bool
		missing, another bool
	}{
		{name: "missing", refused: true, missing: true},
		{name: "another", local: true, refused: true, another: true},
		{name: "committed", local: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCreateWorld(t, true)
			tok := w.keyedToken(t, sender, "acme.ops.b")
			w.commit(tok)
			w.adder.tok, w.cl = tok, newFakeCluster(tok, "s1", "s2")
			w.d.Cluster = w.cl
			if !tc.local {
				delete(w.keys.made, sender)
			}
			if tc.another {
				delete(w.keys.made, sender)
				if _, err := w.keys.EndpointKey(sender, true); err != nil {
					t.Fatal(err)
				}
			}
			finished := 0
			_, err := createEndpoint(context.Background(), w.d, sender, w.rec.Generation, func(context.Context, CreateEndpointResult) error {
				finished++
				return nil
			})
			if !tc.refused {
				if err != nil || finished != 1 {
					t.Fatalf("err = %v, finished %d", err, finished)
				}
				return
			}
			var ke *CreateKeyError
			if !errors.As(err, &ke) || ke.Missing != tc.missing || ke.Sender != sender {
				t.Fatalf("err = %v", err)
			}
			if finished != 0 || w.adder.calls != 0 || w.cl.pushes != 0 || w.ledger.replaced != 0 {
				t.Errorf("finished %d, account reads %d, pushes %d, replaced %d", finished, w.adder.calls, w.cl.pushes, w.ledger.replaced)
			}
			if _, ok := w.keys.made[sender]; ok == tc.missing {
				t.Error("a key was made")
			}
		})
	}
}

// leaseLedger loses the lease at its lost-th check.
type leaseLedger struct {
	*lockLedger
	lost, checks int
}

func (l *leaseLedger) CheckLease(context.Context) error {
	l.checks++
	if l.checks >= l.lost {
		return policyapply.ErrLeaseLost
	}
	return nil
}

// The ledger lease is checked right before the account push and before the credential is issued, on a rerun too.
func TestCreateEndpointChecksTheLease(t *testing.T) {
	for _, tc := range []struct {
		name            string
		done            bool
		lost, pushes    int
		mayBeWrittenYet bool
	}{
		{name: "before the push", lost: 1},
		{name: "before the credential", lost: 2, pushes: 1, mayBeWrittenYet: true},
		{name: "rerun", done: true, lost: 1, mayBeWrittenYet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCreateWorld(t, true)
			tok := w.keyedToken(t, "acme.dev.c")
			w.adder.tok, w.adder.done = tok, tc.done
			if tc.done {
				w.cl = newFakeCluster(tok, "s1", "s2")
				w.d.Cluster = w.cl
			}
			l := &leaseLedger{lockLedger: w.ledger, lost: tc.lost}
			w.d.Ledger = l
			finished := 0
			_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, func(context.Context, CreateEndpointResult) error {
				finished++
				return nil
			})
			var me *CreateMayBeWrittenError
			if !errors.Is(err, policyapply.ErrLeaseLost) || errors.As(err, &me) != tc.mayBeWrittenYet {
				t.Fatalf("err = %v", err)
			}
			if finished != 0 || w.cl.pushes != tc.pushes {
				t.Errorf("finished %d, pushes %d, want 0 and %d", finished, w.cl.pushes, tc.pushes)
			}
		})
	}
}
