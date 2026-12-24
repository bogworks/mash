package policyapply

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
)

func switches(group string, mail, prompt, status, hb listset.Switch) []listset.SwitchEntry {
	return []listset.SwitchEntry{
		{Group: group, Verb: listset.Mail, Switch: mail},
		{Group: group, Verb: listset.Prompt, Switch: prompt},
		{Group: group, Verb: listset.Status, Switch: status},
		{Group: group, Verb: listset.Heartbeat, Switch: hb},
	}
}

// set1 is the first generation: mail is shared in the group and core also has docs on its allow list.
func set1() listset.ListSet {
	return listset.ListSet{
		Owner:    "foo",
		Switches: switches("foo.c", listset.Shared, listset.Closed, listset.Closed, listset.Closed),
		Senders: []listset.SenderLists{
			{Sender: "foo.c.core", Allow: []string{"foo.c.docs"}},
			{Sender: "foo.c.docs"},
			{Sender: "foo.c.sdk"},
		},
	}
}

// set2 closes mail and takes core's allow of docs away: both are template changes of the endpoints concerned.
func set2() listset.ListSet {
	ls := set1()
	ls.Base = 1
	ls.Switches = switches("foo.c", listset.Closed, listset.Closed, listset.Closed, listset.Closed)
	ls.Senders = []listset.SenderLists{{Sender: "foo.c.core"}, {Sender: "foo.c.docs"}, {Sender: "foo.c.sdk"}}
	return ls
}

type keys struct {
	acct    nkeys.KeyPair
	acctPub string
	signers map[string]string // sender -> public key of the endpoint's own scoped key
	revoked string            // a user public key
}

func newKeys(t *testing.T) keys {
	t.Helper()
	kp, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	u, err := nkeys.FromRawSeed(nkeys.PrefixByteUser, make([]byte, 32)) // fixed, so the golden file is stable
	if err != nil {
		t.Fatal(err)
	}
	up, _ := u.PublicKey()
	k := keys{acct: kp, acctPub: pub, signers: map[string]string{}, revoked: up}
	for _, sender := range []string{"foo.c.core", "foo.c.docs", "foo.c.sdk"} {
		k.signerOf(sender)
	}
	return k
}

// signerOf is the public key of the endpoint's own scoped key, made on first use.
func (k keys) signerOf(sender string) string {
	if pub, ok := k.signers[sender]; ok {
		return pub
	}
	sk, _ := nkeys.CreateAccount()
	pub, _ := sk.PublicKey()
	k.signers[sender] = pub
	return pub
}

// trust is the trust of the test worlds: the account key signs every record, so it is the accepted issuer.
func (k keys) trust(t *testing.T) apply.Trust {
	t.Helper()
	tr, err := apply.NewTrust(k.acctPub, "")
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// build makes an account JWT carrying c's endpoint templates as scoped keys (role = sender) and the revoked keys.
func (k keys) build(t *testing.T, c *listset.Compiled, revoked ...string) string {
	t.Helper()
	return k.buildWith(t, c, k.signers, nil, revoked...)
}

// buildWith is build with the given scoped signer keys per sender, and extra plain signing keys.
func (k keys) buildWith(t *testing.T, c *listset.Compiled, signers map[string]string, extra []string, revoked ...string) string {
	t.Helper()
	claims := jwt.NewAccountClaims(k.acctPub)
	for _, e := range extra {
		claims.SigningKeys.Add(e)
	}
	for _, tpl := range c.Endpoints {
		sc := jwt.NewUserScope()
		sc.Key = signers[tpl.Sender]
		if sc.Key == "" {
			sk, _ := nkeys.CreateAccount()
			sc.Key, _ = sk.PublicKey()
			signers[tpl.Sender] = sc.Key
		}
		sc.Role = tpl.Sender
		sc.Template.Permissions = tpl.Permissions
		claims.SigningKeys.AddScopedSigner(sc)
	}
	for _, r := range revoked {
		claims.Revoke(r)
	}
	tok, err := claims.Encode(k.acct)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func compile(t *testing.T, ls listset.ListSet) *listset.Compiled {
	t.Helper()
	c, err := listset.Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type fakeCluster struct {
	mu        sync.Mutex
	names     []string
	expected  int
	jwts      map[string]string
	dropN     map[string]int  // pushes to drop silently, per server
	failPush  map[string]bool // servers that answer 500
	extraAck  string          // a server outside the set that answers a push
	extraCode int             // the code extraAck answers with; 0: 200
	badAck    map[string]bool // servers that take the JWT but answer 500
	reject    map[string]bool // servers that answer OK and keep the record they had
	pushes    []string
	appliedAs map[string]string // servers that report this record as the applied one, whatever they hold
	notLoaded map[string]bool   // servers that report the account as not loaded
	stored    map[string]string // the stored records the claims lookup returns; nil: the same as jwts
	onApplied func(n int)       // runs before the nth answer of AppliedAll (from 1)
	applied   int
	afterPush func()      // runs after each push
	onServers func(n int) // runs before the nth answer of Servers after the first push (from 1)
	asked     int
}

func newCluster(tok string, names ...string) *fakeCluster {
	f := &fakeCluster{names: names, expected: len(names), jwts: map[string]string{}, dropN: map[string]int{}, failPush: map[string]bool{}, badAck: map[string]bool{}}
	for _, n := range names {
		f.jwts[n] = tok
	}
	return f
}

func (f *fakeCluster) Servers(context.Context) (apply.ServerSet, error) {
	f.mu.Lock()
	if len(f.pushes) > 0 {
		f.asked++
	}
	n, hook := f.asked, f.onServers
	f.mu.Unlock()
	if hook != nil && n > 0 {
		hook(n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	set := apply.ServerSet{Names: slices.Clone(f.names), Expected: f.expected}
	for _, n := range f.names {
		set.Servers = append(set.Servers, apply.ServerRef{ID: n, Name: n})
	}
	return set, nil
}

// replace takes server old out of the cluster and puts server name, which applies tok, in its place.
func (f *fakeCluster) replace(old, name, tok string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.names = append(slices.DeleteFunc(slices.Clone(f.names), func(n string) bool { return n == old }), name)
	delete(f.jwts, old)
	f.jwts[name] = tok
}

func (f *fakeCluster) AccountJWTs(context.Context, string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.jwts {
		out[k] = v
	}
	return out, nil
}

// AppliedAll answers from jwts: a server with a record applies it, one with "" has not loaded the account.
func (f *fakeCluster) AppliedAll(context.Context, string) (map[string]apply.Applied, error) {
	f.mu.Lock()
	f.applied++
	n, hook := f.applied, f.onApplied
	f.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]apply.Applied{}
	for k, v := range f.jwts {
		if f.notLoaded[k] {
			out[k] = apply.Applied{Name: k, NotLoaded: true}
		} else if o, ok := f.appliedAs[k]; ok {
			out[k] = apply.Applied{Name: k, JWT: o}
		} else if v == "" {
			out[k] = apply.Applied{Name: k, NotLoaded: true}
		} else {
			out[k] = apply.Applied{Name: k, JWT: v}
		}
	}
	return out, nil
}

// LookupAll answers the stored record of each server: the stored map when set, else jwts.
func (f *fakeCluster) LookupAll(_ context.Context, _ string, expect int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	src := f.jwts
	if f.stored != nil {
		src = f.stored
	}
	var out []string
	keys := make([]string, 0, len(src))
	for k := range src {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, src[k])
	}
	// Like apply.NATS.LookupAll: with an expected count above zero it stops reading at that many replies.
	if expect > 0 && len(out) > expect {
		out = out[:expect]
	}
	return out, nil
}

func (f *fakeCluster) Push(_ context.Context, tok string, _ []string) ([]apply.ServerAck, error) {
	if f.afterPush != nil {
		defer f.afterPush() // after the unlock
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushes = append(f.pushes, tok)
	var acks []apply.ServerAck
	if f.extraAck != "" {
		code := f.extraCode
		if code == 0 {
			code = 200
		}
		acks = append(acks, apply.ServerAck{Server: f.extraAck, ID: f.extraAck, Code: code})
	}
	for _, n := range f.names {
		switch {
		case f.dropN[n] > 0:
			f.dropN[n]--
		case f.reject[n]:
			acks = append(acks, apply.ServerAck{Server: n, ID: n, Code: 200})
		case f.failPush[n]:
			acks = append(acks, apply.ServerAck{Server: n, ID: n, Code: 500, Message: "refused"})
		case f.badAck[n]:
			f.jwts[n] = tok
			acks = append(acks, apply.ServerAck{Server: n, ID: n, Code: 500, Message: "late"})
		default:
			f.jwts[n] = tok
			acks = append(acks, apply.ServerAck{Server: n, ID: n, Code: 200})
		}
	}
	return acks, nil
}

func (f *fakeCluster) set(server, tok string) {
	f.mu.Lock()
	f.jwts[server] = tok
	f.mu.Unlock()
}

// fakeProber refuses a probe unless the server's held generation still reaches the receiver for the probe's sender.
type fakeProber struct {
	cluster *fakeCluster
	byGen   map[uint64]*listset.Compiled
	allow   map[string]bool // servers that wrongly accept everything
}

func (p fakeProber) Refused(_ context.Context, server string, probe ProbeCred, _ Op, subject string) (bool, error) {
	if p.allow[server] {
		return false, nil
	}
	var cands []Candidate
	for g, c := range p.byGen {
		cands = append(cands, Candidate{Generation: g, Compiled: c})
	}
	slices.SortFunc(cands, func(a, b Candidate) int { return int(b.Generation) - int(a.Generation) })
	jwts, _ := p.cluster.AccountJWTs(context.Background(), "")
	g, ok := GenerationOf(jwts[server], cands)
	if !ok {
		return false, errors.New("unknown generation")
	}
	c := p.byGen[g]
	var universe []string
	for _, e := range c.Endpoints {
		universe = append(universe, e.Sender)
	}
	reach, err := listset.ReachOf(c, probe.Sender, universe)
	if err != nil {
		return false, err
	}
	for _, v := range listset.Verbs {
		if recv, found := strings.CutPrefix(subject, listset.Subject(v, "")); found {
			return !slices.Contains(reach[v], recv), nil
		}
	}
	return false, errors.New("bad subject")
}

type fakeWitnesses struct {
	open map[WitnessKey]bool // witnesses still open; every other is closed
	all  []WitnessKey
}

func (w fakeWitnesses) Closed(context.Context) (map[WitnessKey]bool, error) {
	out := map[WitnessKey]bool{}
	for _, k := range w.all {
		out[k] = !w.open[k]
	}
	return out, nil
}

func witnessesFor(servers []string, senders ...string) fakeWitnesses {
	w := fakeWitnesses{open: map[WitnessKey]bool{}}
	for _, s := range servers {
		for _, d := range senders {
			w.all = append(w.all, WitnessKey{s, d})
		}
	}
	return w
}

func fixedNow() time.Time { return time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC) }

// lostKeys is what a fake BaseReader says a push would lose: one answer for each read, then nothing. nil: nothing.
type lostKeys struct {
	keys  []string
	reads int
}

func (l *lostKeys) next() string {
	if l == nil {
		return ""
	}
	l.reads++
	if len(l.keys) == 0 {
		return ""
	}
	k := l.keys[0]
	l.keys = l.keys[1:]
	return k
}
