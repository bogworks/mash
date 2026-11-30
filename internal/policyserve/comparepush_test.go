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
)

// heldStore is one server that holds an account JWT: the Resolver the Issuer reads and the Cluster it pushes to. It
// records every push.
type heldStore struct {
	mu     sync.Mutex
	tok    string
	pushes []string
}

func (h *heldStore) held() string { h.mu.Lock(); defer h.mu.Unlock(); return h.tok }
func (h *heldStore) set(tok string) {
	h.mu.Lock()
	h.tok = tok
	h.mu.Unlock()
}
func (h *heldStore) pushed() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.pushes)
}

func (h *heldStore) Lookup(context.Context, string) (string, error) { return h.held(), nil }
func (h *heldStore) LookupAll(context.Context, string, int) ([]string, error) {
	return []string{h.held()}, nil
}
func (h *heldStore) Servers(context.Context) (apply.ServerSet, error) {
	return apply.ServerSet{Names: []string{"s1"}, Expected: 1}, nil
}

// beforeServers is the Cluster of the store whose server-set ask runs hook once. Revoke asks for the set after it
// has read and signed and before it compares and pushes; the Resolver reads of the store do not trigger it.
type beforeServers struct {
	*heldStore
	hook func()
}

func (b *beforeServers) Servers(ctx context.Context) (apply.ServerSet, error) {
	if f := b.hook; f != nil {
		b.hook = nil
		f()
	}
	return b.heldStore.Servers(ctx)
}

func (h *heldStore) AccountJWTs(context.Context, string) (map[string]string, error) {
	return map[string]string{"s1": h.held()}, nil
}
func (h *heldStore) Push(_ context.Context, tok string, _ []string) ([]apply.ServerAck, error) {
	h.mu.Lock()
	h.pushes = append(h.pushes, tok)
	h.tok = tok
	h.mu.Unlock()
	return []apply.ServerAck{{Server: "s1", Code: 200}}, nil
}

// compareWorld is an Issuer over a heldStore. The fake clock is far enough ahead that Sign never waits.
type compareWorld struct {
	op    nkeys.KeyPair
	acct  string
	store *heldStore
	iss   *Issuer
}

func newCompareWorld(t *testing.T) *compareWorld {
	t.Helper()
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	w := &compareWorld{op: op, acct: pubOf(acct), store: &heldStore{}}
	w.store.tok = w.encode(t, jwt.NewAccountClaims(w.acct))
	trust, err := apply.NewTrust(pubOf(op), "")
	if err != nil {
		t.Fatal(err)
	}
	keys := storeKeys{op: op, groups: map[string]nkeys.KeyPair{"foo.c": newGroupKey()}}
	now := time.Now().Add(time.Hour)
	w.iss = &Issuer{Ctx: context.Background(), Keys: keys, Resolver: w.store, Cluster: w.store, Account: w.acct, Trust: trust, Servers: 1, Owner: "foo",
		Now: func() time.Time { now = now.Add(2 * time.Second); return now }}
	return w
}

func (w *compareWorld) encode(t *testing.T, ac *jwt.AccountClaims) string {
	t.Helper()
	tok, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// coTenant writes the account JWT as another tool would: what the servers hold now, changed by edit, signed by the
// operator key. It waits out the one-second issue-time resolution so the write is the newer JWT.
func (w *compareWorld) coTenant(t *testing.T, edit func(ac *jwt.AccountClaims)) {
	t.Helper()
	ac, err := jwt.DecodeAccountClaims(w.store.held())
	if err != nil {
		t.Fatal(err)
	}
	for time.Now().Unix() <= ac.IssuedAt {
		time.Sleep(20 * time.Millisecond)
	}
	edit(ac)
	w.store.set(w.encode(t, ac))
}

func addExport(ac *jwt.AccountClaims) {
	ac.Exports.Add(&jwt.Export{Name: "co-tenant", Subject: "cotenant.>", Type: jwt.Stream})
}

func (w *compareWorld) compiled(t *testing.T, sw listset.Switch) *listset.Compiled {
	t.Helper()
	c, err := listset.Compile(listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: sw}, {Group: "foo.c", Verb: listset.Prompt, Switch: sw},
			{Group: "foo.c", Verb: listset.Status, Switch: sw}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: sw}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (w *compareWorld) hasExport(t *testing.T, tok string) bool {
	t.Helper()
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(ac.Exports, func(e *jwt.Export) bool { return e.Name == "co-tenant" })
}

func wantChanged(t *testing.T, err error, parts ...string) {
	t.Helper()
	if !errors.Is(err, ErrAccountChanged) {
		t.Fatalf("err = %v, want ErrAccountChanged", err)
	}
	var ce *AccountChangedError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v is not an *AccountChangedError", err)
	}
	for _, p := range parts {
		if !slices.Contains(ce.Changed, p) {
			t.Errorf("changed = %v, want %q named", ce.Changed, p)
		}
		if !strings.Contains(err.Error(), p) {
			t.Errorf("message %q does not name %q", err, p)
		}
	}
	if !strings.Contains(err.Error(), "nothing was pushed") || !strings.Contains(err.Error(), "run the command again") {
		t.Errorf("message %q does not say nothing was pushed and to run again", err)
	}
}

func TestCompareBeforePushUnchanged(t *testing.T) {
	w := newCompareWorld(t)
	tok, err := w.iss.Sign(listset.Record{Generation: 1}, w.compiled(t, listset.Shared))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.iss.CheckBeforePush(context.Background(), tok); err != nil {
		t.Fatalf("nothing changed, got %v", err)
	}
	if err := w.iss.CheckBeforePush(context.Background(), "not-built-here"); err == nil {
		t.Error("a JWT that Sign did not build was allowed")
	}
}

func TestCompareBeforePushNamesTheChange(t *testing.T) {
	cases := []struct {
		name string
		edit func(ac *jwt.AccountClaims)
		want []string
	}{
		{"export", addExport, []string{"exports"}},
		{"revocation", func(ac *jwt.AccountClaims) { u, _ := nkeys.CreateUser(); ac.Revoke(pubOf(u)) }, []string{"revocations"}},
		{"signing key", func(ac *jwt.AccountClaims) { ac.SigningKeys.Add(pubOf(newGroupKey())) }, []string{"signing keys"}},
		{"limits", func(ac *jwt.AccountClaims) { ac.Limits.Conn = 7 }, []string{"limits"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newCompareWorld(t)
			tok, err := w.iss.Sign(listset.Record{Generation: 1}, w.compiled(t, listset.Shared))
			if err != nil {
				t.Fatal(err)
			}
			w.coTenant(t, tc.edit)
			wantChanged(t, w.iss.CheckBeforePush(context.Background(), tok), tc.want...)
		})
	}
}

// TestAT015CompareBeforePush is AT-015 on fakes: a narrowing generation is built, a co-tenant writes the account JWT
// (one added export) between the read and the push, the push step pushes nothing, names the export and says to run
// again; the run again pushes and keeps the export. (The real-server harness of AT-011 does not drive an Issuer.)
func TestAT015CompareBeforePush(t *testing.T) {
	ctx := context.Background()
	w := newCompareWorld(t)
	// Generation 1 is in force.
	tok1, err := w.iss.Sign(listset.Record{Generation: 1}, w.compiled(t, listset.Shared))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.iss.CheckBeforePush(ctx, tok1); err != nil {
		t.Fatal(err)
	}
	if _, err := w.store.Push(ctx, tok1, nil); err != nil {
		t.Fatal(err)
	}
	// Generation 2 narrows it; the co-tenant writes between its read and its push.
	narrow := w.compiled(t, listset.Closed)
	tok2, err := w.iss.Sign(listset.Record{Generation: 2}, narrow)
	if err != nil {
		t.Fatal(err)
	}
	w.coTenant(t, addExport)
	co := w.store.held()
	err = w.iss.CheckBeforePush(ctx, tok2)
	wantChanged(t, err, "exports")
	if got := w.store.pushed(); len(got) != 1 || got[0] != tok1 {
		t.Errorf("pushes = %d, want only generation 1's", len(got))
	}
	if w.store.held() != co || !w.hasExport(t, w.store.held()) {
		t.Error("the co-tenant's account JWT is not what the servers hold")
	}
	// Run again: the generation is built from what the servers hold now, and pushed.
	tok2b, err := w.iss.Sign(listset.Record{Generation: 2}, narrow)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.iss.CheckBeforePush(ctx, tok2b); err != nil {
		t.Fatalf("run again: %v", err)
	}
	if _, err := w.store.Push(ctx, tok2b, nil); err != nil {
		t.Fatal(err)
	}
	if !w.hasExport(t, w.store.held()) {
		t.Error("the export did not survive the second run")
	}
}

// TestAT015RevokeCompareBeforePush is the Revoke variant: the export lands between Revoke's read and its push.
func TestAT015RevokeCompareBeforePush(t *testing.T) {
	ctx := context.Background()
	w := newCompareWorld(t)
	u, _ := nkeys.CreateUser()
	pub := pubOf(u)
	w.iss.Cluster = &beforeServers{heldStore: w.store, hook: func() { w.coTenant(t, addExport) }}
	_, err := w.iss.Revoke(ctx, []string{pub})
	wantChanged(t, err, "exports")
	if n := len(w.store.pushed()); n != 0 {
		t.Errorf("pushed %d JWTs, want none", n)
	}
	if !w.hasExport(t, w.store.held()) {
		t.Fatal("the co-tenant's export is gone")
	}
	tok, err := w.iss.Revoke(ctx, []string{pub})
	if err != nil {
		t.Fatalf("run again: %v", err)
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ac.Revocations[pub]; !ok || !w.hasExport(t, tok) || !w.hasExport(t, w.store.held()) {
		t.Error("the second run did not revoke the key and keep the export")
	}
}

// twoServers is a Resolver over two servers that each hold their own copy of the account JWT.
type twoServers struct {
	mu   sync.Mutex
	toks [2]string
}

func (m *twoServers) set(i int, tok string) { m.mu.Lock(); m.toks[i] = tok; m.mu.Unlock() }
func (m *twoServers) Lookup(context.Context, string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.toks[0], nil
}
func (m *twoServers) LookupAll(context.Context, string, int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return []string{m.toks[0], m.toks[1]}, nil
}

func (m *twoServers) Servers(context.Context) (apply.ServerSet, error) {
	return apply.ServerSet{Names: []string{"s1", "s2"}, Expected: 2}, nil
}
func (m *twoServers) Push(context.Context, string, []string) ([]apply.ServerAck, error) {
	return nil, nil
}

// TestCompareBeforePushChecksEveryServer: s1 holds the newest copy, s2 an older one. Before the push s2 takes another
// tool's update that is newer than its copy, still older than s1's copy, so the newest JWT is unchanged. The compare still refuses.
func TestCompareBeforePushChecksEveryServer(t *testing.T) {
	ctx := context.Background()
	w := newCompareWorld(t)
	// Encode stamps the issue time, so the three copies are made a second apart: old < other tool's update < newest.
	at := func(edit func(ac *jwt.AccountClaims)) string {
		time.Sleep(1100 * time.Millisecond)
		ac := jwt.NewAccountClaims(w.acct)
		if edit != nil {
			edit(ac)
		}
		return w.encode(t, ac)
	}
	s2Old, s2Update, s1Newest := at(nil), at(addExport), at(nil)
	rs := &twoServers{}
	rs.toks = [2]string{s1Newest, s2Old}
	w.iss.Resolver = rs
	w.iss.Servers = 2

	tok, err := w.iss.Sign(listset.Record{Generation: 1}, w.compiled(t, listset.Shared))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.iss.CheckBeforePush(ctx, tok); err != nil {
		t.Fatalf("copies unchanged, got %v", err)
	}
	rs.set(1, s2Update)
	wantChanged(t, w.iss.CheckBeforePush(ctx, tok), "issued-at")
	if n := len(w.store.pushed()); n != 0 {
		t.Errorf("pushed %d JWTs, want none", n)
	}
}
