package policyserve

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// memCluster is a stateful cluster: each server holds one account JWT, a push replaces it on every server that is not
// down, and onServers runs at the start of each read of the server set, which a read of the records follows.
type memCluster struct {
	mu        sync.Mutex
	names     []string
	jwts      map[string]string
	down      map[string]bool
	notLoaded map[string]bool // servers that have not loaded the account: only their stored record answers
	reject    map[string]bool // servers that answer OK to a push and keep the record they had
	failPush  map[string]bool // servers that refuse a push
	noAck     map[string]bool // servers that never answer a push
	pushes    []string
	asked     int
	onServers func(n int, c *memCluster)
	unknown   string // the stored record of a server that only the claims lookup reaches; "": there is none
}

func newMemCluster(tok string, names ...string) *memCluster {
	c := &memCluster{names: names, jwts: map[string]string{}, down: map[string]bool{}, notLoaded: map[string]bool{}}
	for _, n := range names {
		c.jwts[n] = tok
	}
	return c
}

func (c *memCluster) Servers(context.Context) (apply.ServerSet, error) {
	c.mu.Lock()
	c.asked++
	n, hook := c.asked, c.onServers
	c.mu.Unlock()
	if hook != nil {
		hook(n, c)
	}
	set := apply.ServerSet{Names: slices.Clone(c.names), Expected: len(c.names)}
	for _, n := range c.names {
		set.Servers = append(set.Servers, apply.ServerRef{ID: n, Name: n})
	}
	return set, nil
}

func (c *memCluster) AccountJWTs(context.Context, string) (map[string]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]string{}
	for k, v := range c.jwts {
		out[k] = v
	}
	return out, nil
}

func (c *memCluster) AppliedAll(context.Context, string) (map[string]apply.Applied, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]apply.Applied{}
	for k, v := range c.jwts {
		if c.notLoaded[k] {
			out[k] = apply.Applied{Name: k, NotLoaded: true}
			continue
		}
		out[k] = apply.Applied{Name: k, JWT: v}
	}
	return out, nil
}

func (c *memCluster) LookupAll(_ context.Context, _ string, expect int) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, n := range c.names {
		out = append(out, c.jwts[n])
	}
	if c.unknown != "" {
		out = append(out, c.unknown)
	}
	if expect > 0 && len(out) > expect {
		out = out[:expect] // as the transport: it stops once that many answered
	}
	return out, nil
}

func (c *memCluster) Lookup(context.Context, string) (string, error) { return c.jwts[c.names[0]], nil }

func (c *memCluster) Push(_ context.Context, tok string, _ []string) ([]apply.ServerAck, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pushes = append(c.pushes, tok)
	var acks []apply.ServerAck
	for _, n := range c.names {
		if c.down[n] || c.noAck[n] {
			continue
		}
		if c.failPush[n] {
			acks = append(acks, apply.ServerAck{Server: n, ID: n, Code: 500, Message: "refused"})
			continue
		}
		if !c.reject[n] {
			c.jwts[n] = tok
		}
		acks = append(acks, apply.ServerAck{Server: n, ID: n, Code: 200})
	}
	return acks, nil
}

func (c *memCluster) pushed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pushes)
}

type epWorld struct {
	op       nkeys.KeyPair
	acct     string
	keys     storeKeys
	plain    string
	foreign  string
	ownKey   string
	keptKey  string
	revoked  string
	newKey   string
	template listset.EndpointTemplate
	trust    apply.Trust
	start    string
}

const newSender = "foo.c.new"

// newEpWorld makes an account JWT with a plain key, another tool's scoped key, an own endpoint key, another owner's
// kept key and a revocation, and a key store that also holds the new endpoint's key.
func newEpWorld(t *testing.T) *epWorld {
	t.Helper()
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	w := &epWorld{op: op, acct: pubOf(acct)}
	w.keys = storeKeys{op: op, endpoints: map[string]nkeys.KeyPair{
		"foo.c.x": newEndpointKey(), "bar.d.y": newEndpointKey(), newSender: newEndpointKey(),
	}}
	w.plain, w.foreign = pubOf(newEndpointKey()), pubOf(newEndpointKey())
	w.ownKey, w.keptKey, w.newKey = pubOf(w.keys.endpoints["foo.c.x"]), pubOf(w.keys.endpoints["bar.d.y"]), pubOf(w.keys.endpoints[newSender])
	u, _ := nkeys.CreateUser()
	w.revoked = pubOf(u)
	ac := jwt.NewAccountClaims(w.acct)
	ac.SigningKeys.Add(w.plain)
	addForeignScoped(ac, w.foreign)
	for g, k := range map[string]string{"foo.c.x": w.ownKey, "bar.d.y": w.keptKey} {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = k, g
		sc.Template.Pub.Allow.Add("keep." + g)
		ac.SigningKeys.AddScopedSigner(sc)
	}
	ac.Revoke(w.revoked)
	tok, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	w.start = tok
	w.trust, err = apply.NewTrust(pubOf(op), "")
	if err != nil {
		t.Fatal(err)
	}
	w.template = listset.EndpointTemplate{Sender: newSender}
	w.template.Permissions.Pub.Allow.Add("agents.mail.foo.c.new")
	return w
}

func (w *epWorld) issuer(cl *memCluster) *Issuer {
	now := time.Now().Add(5 * time.Second)
	return &Issuer{Ctx: context.Background(), Keys: w.keys, Cluster: cl, Resolver: cl, Account: w.acct, Trust: w.trust,
		Servers: len(cl.names), Owner: "foo", Now: func() time.Time { return now }}
}

func (w *epWorld) input(cl *memCluster, iss *Issuer) policyapply.WriteEndpointInput {
	return policyapply.WriteEndpointInput{Cluster: cl, Issuer: iss, Endpoint: w.template, Owner: "foo", Account: w.acct,
		Trust: w.trust, Servers: len(cl.names)}
}

func decode(t *testing.T, tok string) *jwt.AccountClaims {
	t.Helper()
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return ac
}

// sameID signs a and b in the same second until their claims IDs are equal: the ID is made from the general claims only
// (issuer, subject, issue time), so two account records signed in one second share it. No test waits a second to tell
// them apart.
func sameID(t *testing.T, a, b *jwt.AccountClaims, op nkeys.KeyPair) (string, string) {
	t.Helper()
	for range 1000 {
		ta, err := a.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		tb, err := b.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		if decode(t, ta).ID == decode(t, tb).ID {
			if ta == tb {
				t.Fatal("the two records are the same record")
			}
			return ta, tb
		}
	}
	t.Fatal("two records never shared an ID")
	return "", ""
}

// revokedTwin is w.start and a copy of it with one more revocation, both with the same claims ID.
func (w *epWorld) revokedTwin(t *testing.T) (start, moved string) {
	t.Helper()
	other := decode(t, w.start)
	u, _ := nkeys.CreateUser()
	other.Revoke(pubOf(u))
	return sameID(t, decode(t, w.start), other, w.op)
}

// AT-012: AddEndpoint adds exactly one scoped key and carries every other key and claim unchanged.
func TestAddEndpointAddsOneKeyAndKeepsTheRest(t *testing.T) {
	w := newEpWorld(t)
	cl := newMemCluster(w.start, "s1")
	tok, done, err := w.issuer(cl).AddEndpoint(context.Background(), w.template)
	if err != nil || done {
		t.Fatalf("done = %v, err = %v", done, err)
	}
	before, after := decode(t, w.start), decode(t, tok)
	if got := len(after.SigningKeys.Keys()); got != len(before.SigningKeys.Keys())+1 {
		t.Fatalf("%d keys, was %d", got, len(before.SigningKeys.Keys()))
	}
	sc := scopeOf(t, after, w.newKey)
	if sc.Role != newSender || !slices.Equal(sc.Template.Pub.Allow, w.template.Permissions.Pub.Allow) {
		t.Errorf("the new key's scope is %+v", sc)
	}
	if !after.SigningKeys.Contains(w.plain) {
		t.Error("the plain key was dropped")
	}
	for _, k := range []string{w.foreign, w.ownKey, w.keptKey} {
		a, _ := before.SigningKeys.GetScope(k)
		b, _ := after.SigningKeys.GetScope(k)
		if policyapply.ScopeKey(a) != policyapply.ScopeKey(b) || b == nil {
			t.Errorf("key %.8s changed", k)
		}
	}
	if after.Revocations[w.revoked] == 0 {
		t.Error("the revocation was dropped")
	}
	if parts := apply.ChangedParts(before, after); !slices.Equal(parts, []string{"signing keys"}) {
		t.Errorf("changed parts %v", parts)
	}
}

// A rerun over a record that already carries the key finds it: done, nothing signed, no second key.
func TestAddEndpointRerunIsDone(t *testing.T) {
	w := newEpWorld(t)
	cl := newMemCluster(w.start, "s1")
	tok, _, err := w.issuer(cl).AddEndpoint(context.Background(), w.template)
	if err != nil {
		t.Fatal(err)
	}
	cl2 := newMemCluster(tok, "s1")
	tok2, done, err := w.issuer(cl2).AddEndpoint(context.Background(), w.template)
	if err != nil || !done || tok2 != tok {
		t.Fatalf("tok %q done %v err %v", tok2, done, err)
	}
	// the same key under another template is not this endpoint's rerun
	other := w.template
	other.Permissions.Pub.Allow.Add("more.>")
	if _, _, err := w.issuer(cl2).AddEndpoint(context.Background(), other); err == nil {
		t.Error("another template was accepted")
	}
}

// Every server proved: nil, the key is on every server once.
func TestWriteEndpointProvedOnAllServers(t *testing.T) {
	w := newEpWorld(t)
	cl := newMemCluster(w.start, "s1", "s2")
	if _, err := policyapply.WriteEndpoint(context.Background(), w.input(cl, w.issuer(cl))); err != nil {
		t.Fatal(err)
	}
	for n, tok := range cl.jwts {
		if scopeOf(t, decode(t, tok), w.newKey).Role != newSender {
			t.Errorf("server %s has no key", n)
		}
	}
	if cl.pushed() != 1 {
		t.Errorf("%d pushes", cl.pushed())
	}
}

// AT-015: the account moved after it was read: nothing is pushed and the change is named.
func TestWriteEndpointAccountMovedPushesNothing(t *testing.T) {
	w := newEpWorld(t)
	start, moved := w.revokedTwin(t)
	cl := newMemCluster(start, "s1")
	cl.onServers = func(n int, c *memCluster) {
		if n == 3 { // 1 is AddEndpoint's read, 2 the set to push to, 3 the read before the push
			c.mu.Lock()
			c.jwts["s1"] = moved
			c.mu.Unlock()
		}
	}
	_, err := policyapply.WriteEndpoint(context.Background(), w.input(cl, w.issuer(cl)))
	if err == nil || !strings.Contains(err.Error(), "revocations") || !strings.Contains(err.Error(), "nothing was pushed") {
		t.Fatalf("err = %v", err)
	}
	if cl.pushed() != 0 {
		t.Fatal("pushed")
	}
}

// movingServers is a cluster whose account record changes while the server set is being asked for.
type movingServers struct {
	*memCluster
	moved string
}

func (c movingServers) Servers(ctx context.Context) (apply.ServerSet, error) {
	c.mu.Lock()
	for _, n := range c.names {
		c.jwts[n] = c.moved
	}
	c.mu.Unlock()
	return c.memCluster.Servers(ctx)
}

// REQ-014: the compare is immediately before the push, so a write made while the server set is asked for (it waits
// for replies) is seen, and nothing is pushed over it.
func TestWriteEndpointAccountMovedDuringServerDiscoveryPushesNothing(t *testing.T) {
	w := newEpWorld(t)
	start, moved := w.revokedTwin(t)
	cl := newMemCluster(start, "s1")
	in := w.input(cl, w.issuer(cl))
	in.Cluster = movingServers{memCluster: cl, moved: moved}
	_, err := policyapply.WriteEndpoint(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "nothing was pushed") {
		t.Errorf("err = %v", err)
	}
	if cl.pushed() != 0 {
		t.Error("pushed over the other write")
	}
}

// One server down: a typed partial error, and a rerun with the same key adds no second key.
func TestWriteEndpointPartialThenRerun(t *testing.T) {
	w := newEpWorld(t)
	cl := newMemCluster(w.start, "s1", "s2")
	cl.down["s2"] = true
	_, err := policyapply.WriteEndpoint(context.Background(), w.input(cl, w.issuer(cl)))
	var pe *policyapply.PartialWriteError
	if !errors.As(err, &pe) || err.Error() != "written to 1 of 2 servers" || !slices.Equal(pe.Took, []string{"s1"}) || pe.NotTook["s2"] == "" {
		t.Fatalf("err = %v, %+v", err, pe)
	}
	// s2 comes back holding the record (the servers agree on it again): the rerun finds the key and pushes nothing
	cl.mu.Lock()
	cl.jwts["s2"] = cl.jwts["s1"]
	cl.down["s2"] = false
	cl.mu.Unlock()
	if _, err := policyapply.WriteEndpoint(context.Background(), w.input(cl, w.issuer(cl))); err != nil {
		t.Fatal(err)
	}
	if cl.pushed() != 1 {
		t.Errorf("%d pushes", cl.pushed())
	}
	ac := decode(t, cl.jwts["s1"])
	n := 0
	for _, k := range ac.SigningKeys.Keys() {
		if sc, _ := ac.SigningKeys.GetScope(k); sc != nil && sc.(*jwt.UserScope).Role == newSender {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d keys for the endpoint", n)
	}
}

// A record over a server's limit is refused before any push.
func TestWriteEndpointOversizeRefusedBeforePush(t *testing.T) {
	w := newEpWorld(t)
	cl := newMemCluster(w.start, "s1")
	in := w.input(cl, w.issuer(cl))
	in.Limits = []listset.ServerLimits{{Server: "s1", MaxAccountJWT: 200}}
	_, err := policyapply.WriteEndpoint(context.Background(), in)
	var se *policyapply.EndpointSizeError
	if !errors.As(err, &se) || len(se.Problems) != 1 {
		t.Fatalf("err = %v", err)
	}
	if cl.pushed() != 0 {
		t.Fatal("pushed")
	}
}

// A rerun finds the key on the record the servers that loaded the account agree on, but a server that has not loaded it
// stores the old record: the write is not proved there, so WriteEndpoint is a partial write and nothing more is pushed.
func TestWriteEndpointRerunProvesTheServerThatHasNotLoadedTheAccount(t *testing.T) {
	w := newEpWorld(t)
	cl := newMemCluster(w.start, "s1", "s2", "s3")
	tok, _, err := w.issuer(cl).AddEndpoint(context.Background(), w.template)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"s1", "s2"} {
		cl.jwts[n] = tok
	}
	cl.notLoaded["s3"] = true // stores w.start, without the key
	in := w.input(cl, w.issuer(cl))
	got, err := policyapply.WriteEndpoint(context.Background(), in)
	var pe *policyapply.PartialWriteError
	if !errors.As(err, &pe) || !slices.Equal(pe.Took, []string{"s1", "s2"}) || pe.NotTook["s3"] == "" {
		t.Fatalf("err = %v, %+v", err, pe)
	}
	if !got.Done || got.Token != tok || cl.pushed() != 0 {
		t.Errorf("done %v, pushes %d", got.Done, cl.pushed())
	}
	// the third server stores the record: proved on all three
	cl.jwts["s3"] = tok
	got, err = policyapply.WriteEndpoint(context.Background(), in)
	if err != nil || got.Proved != 3 {
		t.Fatalf("err %v, proved %d", err, got.Proved)
	}
}

// REQ-011: the push is answered OK and every server keeps the record before it: KeptPrevious. One server that took it,
// or one that refused or did not answer the push, is a plain partial write.
func TestWriteEndpointRejectedByEveryServer(t *testing.T) {
	w := newEpWorld(t)
	for _, c := range []struct {
		name   string
		reject []string
		setup  func(*memCluster)
		want   bool
	}{
		{"all", []string{"s1", "s2"}, nil, true},
		{"one", []string{"s2"}, nil, false},
		{"one refuses", []string{"s1"}, func(c *memCluster) { c.failPush = map[string]bool{"s2": true} }, false},
		{"one does not answer", []string{"s1"}, func(c *memCluster) { c.noAck = map[string]bool{"s2": true} }, false},
		{"one has not loaded the account", []string{"s1", "s2"}, func(c *memCluster) { c.notLoaded["s2"] = true }, true},
		// A responder nobody knows holds a stored record: what it applies is not known.
		{"one has not loaded the account, and an unknown server answers", []string{"s1", "s2"}, func(c *memCluster) {
			c.notLoaded["s2"], c.unknown = true, w.start
		}, false},
	} {
		cl := newMemCluster(w.start, "s1", "s2")
		cl.reject = map[string]bool{}
		for _, n := range c.reject {
			cl.reject[n] = true
		}
		if c.setup != nil {
			c.setup(cl)
		}
		_, err := policyapply.WriteEndpoint(context.Background(), w.input(cl, w.issuer(cl)))
		var pe *policyapply.PartialWriteError
		if !errors.As(err, &pe) || pe.KeptPrevious != c.want {
			t.Errorf("%s: err = %v, %+v", c.name, err, pe)
		}
	}
}

// A record the library refuses to encode is still reported as the account being full, with nothing pushed (#2578).
func TestWriteEndpointOverTheLibrarysCapSaysFull(t *testing.T) {
	w := newEpWorld(t)
	w.start = fillAccount(t, w.start, w.op, jwt.MaxTokenSize-1000)
	w.template.Permissions.Pub.Allow.Add("agents.mail.foo.c." + strings.Repeat("n", 2000))
	cl := newMemCluster(w.start, "s1")
	_, err := policyapply.WriteEndpoint(context.Background(), w.input(cl, w.issuer(cl)))
	var se *policyapply.EndpointSizeError
	if !errors.As(err, &se) || len(se.Problems) != 1 || se.Bytes <= jwt.MaxTokenSize {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(se.Error(), "is full: ") || !strings.Contains(se.Error(), "over the 1048576 byte limit") {
		t.Errorf("err = %v", se)
	}
	if cl.pushed() != 0 {
		t.Fatal("pushed")
	}
}

// fillAccount is tok, signed again with a description that brings it to within a few bytes under size.
func fillAccount(t *testing.T, tok string, op nkeys.KeyPair, size int) string {
	t.Helper()
	ac := decode(t, tok)
	ac.Description = strings.Repeat("d", (size-len(tok))*3/4-64)
	out, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > size || len(out) < size-500 {
		t.Fatalf("filled to %d, want just under %d", len(out), size)
	}
	return out
}
