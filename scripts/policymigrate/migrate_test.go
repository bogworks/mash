package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// ---- fakes ----

type fakeIssues struct {
	recs           map[string][]store.Issued // key -> history
	truncated      bool
	pushedOut      bool
	nextUnprovable string // the key whose history has no room for another entry
	records        int
}

func (f *fakeIssues) Issued(context.Context) ([]store.Issued, bool, error) {
	var out []store.Issued
	for _, h := range f.recs {
		out = append(out, h[len(h)-1])
	}
	return out, true, nil
}

func (f *fakeIssues) IssuedHistoryByKey(_ context.Context, k string) (admin.IssuedTimes, bool, error) {
	h, ok := f.recs[k]
	if !ok {
		return admin.IssuedTimes{}, false, nil
	}
	var t admin.IssuedTimes
	for _, r := range h {
		at, _ := time.Parse(time.RFC3339, r.IssuedAt)
		if at.After(t.Max) {
			t.Max = at
		}
		t.Latest = at
		if at, err := time.Parse(time.RFC3339, r.MaxIssuedAt); err == nil {
			t.Covered = true
			if at.After(t.Max) {
				t.Max = at
			}
		}
	}
	t.Revisions, t.Truncated, t.PushedOut, t.NextUnprovable = len(h), f.truncated, f.pushedOut, k == f.nextUnprovable
	return t, true, nil
}

func (f *fakeIssues) RecordIssuedChecked(_ context.Context, r store.Issued) error {
	f.records++
	f.recs[r.PublicKey] = append(f.recs[r.PublicKey], r)
	return nil
}

type fakeKeys struct {
	seeds   map[string][]byte
	created int
	before  func() // runs before the lock is given, as the command that held it
}

// EndpointKey returns a fresh key pair read from the stored seed, as the key store reads its file: the caller wipes it.
func (f *fakeKeys) EndpointKey(sender string, create bool) (nkeys.KeyPair, error) {
	if seed, ok := f.seeds[sender]; ok {
		return nkeys.FromSeed(seed)
	}
	if !create {
		return nil, errors.New("no key")
	}
	kp, _ := nkeys.CreateAccount()
	seed, _ := kp.Seed()
	f.seeds[sender] = slices.Clone(seed) // Wipe zeroes the buffer Seed returns
	f.created++
	return kp, nil
}

func (f *fakeKeys) WriteAccount(_ time.Duration, write func() error) error {
	if f.before != nil {
		f.before()
	}
	return write()
}

func (f *fakeKeys) EndpointPublics() (map[string]string, error) {
	out := map[string]string{}
	for s, seed := range f.seeds {
		kp, _ := nkeys.FromSeed(seed)
		out[s], _ = kp.PublicKey()
	}
	return out, nil
}

type fakeSigner struct{ keys *fakeKeys }

func (f fakeSigner) SignUser(sender string, uc *jwt.UserClaims) (string, error) {
	kp, err := f.keys.EndpointKey(sender, false)
	if err != nil {
		return "", err
	}
	return uc.Encode(kp)
}

type fakeAccount struct {
	op      nkeys.KeyPair
	acct    string
	token   string
	limits  []listset.ServerLimits
	writes  int
	servers int
	conns   []apply.ConnzServer
	keys    *fakeKeys
	held    []string // when set, the record each server holds (a split state)
	failAt  int      // a Write reaches server 1 only, and fails, while set

	beforeSign func()   // runs before Sign reads the record
	changed    bool     // Write finds the record changed
	bases      []string // the signing base of each Write
}

func (f *fakeAccount) Limits(context.Context) ([]listset.ServerLimits, error) { return f.limits, nil }

func (f *fakeAccount) Tokens(context.Context) ([]string, error) {
	toks := append([]string(nil), f.held...)
	for len(toks) < f.servers {
		toks = append(toks, f.token)
	}
	return toks, nil
}

func (f *fakeAccount) Claims(ctx context.Context) ([]*jwt.AccountClaims, error) {
	var out []*jwt.AccountClaims
	toks, _ := f.Tokens(ctx)
	for _, t := range toks {
		ac, err := jwt.DecodeAccountClaims(t)
		if err != nil {
			return nil, err
		}
		out = append(out, ac)
	}
	return out, nil
}

func (f *fakeAccount) Sign(_ context.Context, c *listset.Compiled) (string, string, error) {
	if f.beforeSign != nil {
		f.beforeSign()
	}
	if len(f.held) > 1 && f.held[0] != f.held[1] {
		return "", "", errors.New("the servers disagree on the applied account record")
	}
	ac, _ := jwt.DecodeAccountClaims(f.token)
	for k := range ac.SigningKeys {
		if sc, ok := ac.SigningKeys.GetScope(k); ok {
			if us, ok := sc.(*jwt.UserScope); ok && strings.HasPrefix(us.Role, c.Owner+".") {
				delete(ac.SigningKeys, k)
			}
		}
	}
	for _, e := range c.Endpoints {
		sc := jwt.NewUserScope()
		pubs, _ := f.keys.EndpointPublics()
		sc.Key = pubs[e.Sender]
		sc.Role = e.Sender
		sc.Template.Permissions = e.Permissions
		ac.SigningKeys.AddScopedSigner(sc)
	}
	tok, err := ac.Encode(f.op)
	return tok, f.token, err
}

func (f *fakeAccount) Write(_ context.Context, base, token string) error {
	f.bases = append(f.bases, base)
	if f.changed {
		return errRecordChanged
	}
	f.writes++
	if f.failAt > 0 {
		f.held = []string{token, f.token}
		return errors.New("server 2 did not answer")
	}
	f.held = nil
	f.token = token
	return nil
}

func (f *fakeAccount) Connz(context.Context) ([]apply.ConnzServer, error) { return f.conns, nil }

func (f *fakeAccount) revoke(at map[string]time.Time) {
	ac, _ := jwt.DecodeAccountClaims(f.token)
	if ac.Revocations == nil {
		ac.Revocations = jwt.RevocationList{}
	}
	for k, t := range at {
		ac.Revocations[k] = t.Unix()
	}
	f.token, _ = ac.Encode(f.op)
}

type fakeRevoker struct {
	acct  *fakeAccount
	calls []map[string]time.Time
	fail  bool
	err   error // answered instead of revoking
}

func (f *fakeRevoker) RevokeAt(_ context.Context, at map[string]time.Time) error {
	f.calls = append(f.calls, at)
	if f.err != nil {
		return f.err
	}
	if f.fail {
		return errors.New("a server did not answer")
	}
	f.acct.revoke(at)
	return nil
}

// ---- fixture ----

type fixture struct {
	t      *testing.T
	m      *Migration
	issues *fakeIssues
	keys   *fakeKeys
	acct   *fakeAccount
	rev    *fakeRevoker
	out    *bytes.Buffer
	users  map[string]nkeys.KeyPair // address -> old user key
	state  string
}

var addrs = []string{"alice.home.laptop", "alice.home.phone"}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	op, _ := nkeys.CreateOperator()
	ak, _ := nkeys.CreateAccount()
	apub, _ := ak.PublicKey()
	opub, _ := op.PublicKey()
	_ = opub
	base := jwt.NewAccountClaims(apub)
	// another owner's scoped key and a plain signing key must survive step 1
	foreign, _ := nkeys.CreateAccount()
	fpub, _ := foreign.PublicKey()
	fs := jwt.NewUserScope()
	fs.Key, fs.Role = fpub, "bob.work.desk"
	base.SigningKeys.AddScopedSigner(fs)
	tok, err := base.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, out: &bytes.Buffer{}, users: map[string]nkeys.KeyPair{}, state: filepath.Join(t.TempDir(), "state")}
	f.issues = &fakeIssues{recs: map[string][]store.Issued{}}
	f.keys = &fakeKeys{seeds: map[string][]byte{}}
	f.acct = &fakeAccount{op: op, acct: apub, token: tok, servers: 2, keys: f.keys}
	f.rev = &fakeRevoker{acct: f.acct}
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	for _, a := range addrs {
		kp, _ := nkeys.CreateUser()
		pub, _ := kp.PublicKey()
		f.users[a] = kp
		ad, _ := sap.ParseAddress(a)
		f.issues.recs[pub] = []store.Issued{{PublicKey: pub, Address: ad.Flat(), Owner: "alice", Kind: store.IssuedEndpoint,
			Tags: []string{}, IssuedAt: old, Purpose: store.PurposeIssue}}
	}
	// a probe, another owner's endpoint, an admin and a revoked endpoint are not migrated
	for i, r := range []store.Issued{
		{Address: "alice_home_probe", Owner: "alice", Kind: store.IssuedEndpoint, Purpose: store.PurposeProbe},
		{Address: "bob_work_desk", Owner: "bob", Kind: store.IssuedEndpoint},
		{Address: "alice_admin_root", Owner: "alice", Kind: store.IssuedAdmin},
		{Address: "alice_home_gone", Owner: "alice", Kind: store.IssuedEndpoint, RevokedAt: old},
	} {
		kp, _ := nkeys.CreateUser()
		r.PublicKey, _ = kp.PublicKey()
		r.IssuedAt = old
		_ = i
		f.issues.recs[r.PublicKey] = []store.Issued{r}
	}
	f.m = &Migration{Owner: "alice", Account: apub, State: f.state, Issues: f.issues, Keys: f.keys,
		Signer: fakeSigner{f.keys}, Acct: f.acct, Conns: f.acct, Revoker: f.rev, Clock: realClock{}, Out: f.out}
	return f
}

// keyStep runs step 1 and fixes the fake's key lookup.
func (f *fixture) keyStep() error {
	return f.m.StepKeys(context.Background())
}

func (f *fixture) pub(a string) string { p, _ := f.keys.EndpointPublics(); return p[a] }

func (f *fixture) oldKey(a string) string { p, _ := f.users[a].PublicKey(); return p }

func (f *fixture) credStep() error { return f.m.StepCredentials(context.Background()) }

func (f *fixture) newIat(a string) int64 {
	f.t.Helper()
	ad, _ := sap.ParseAddress(a)
	for _, r := range f.issues.recs {
		if r[len(r)-1].Address == ad.Flat() {
			at, _ := time.Parse(time.RFC3339, r[len(r)-1].IssuedAt)
			return at.Unix()
		}
	}
	f.t.Fatal("no record", a)
	return 0
}

// ---- step 1 ----

func TestKeysTemplatesAreThe05xPermissionSet(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	if f.acct.writes != 1 {
		t.Fatalf("writes = %d, want 1", f.acct.writes)
	}
	ac, _ := jwt.DecodeAccountClaims(f.acct.token)
	for _, a := range addrs {
		ad, _ := sap.ParseAddress(a)
		sc, ok := ac.SigningKeys.GetScope(f.pub(a))
		if !ok {
			t.Fatalf("%s: no scoped key", a)
		}
		us := sc.(*jwt.UserScope)
		if us.Role != a {
			t.Errorf("%s: role %q", a, us.Role)
		}
		if !permsEqual(us.Template.Permissions, *admin.Permissions(ad)) {
			t.Errorf("%s: template is not admin.Permissions", a)
		}
	}
	if len(ac.SigningKeys) != len(addrs)+1 {
		t.Errorf("signing keys = %d, want %d (the other owner's key is kept)", len(ac.SigningKeys), len(addrs)+1)
	}
	if !strings.Contains(f.out.String(), "Next: policymigrate credentials") {
		t.Errorf("no next step:\n%s", f.out)
	}
}

func TestKeysSizeRefusalCountsRevocationsAndPushesNothing(t *testing.T) {
	f := newFixture(t)
	eps, _ := f.m.endpoints(context.Background())
	c, _ := f.m.compile(eps)
	// the limit that fits the account with no revocation entry and not with the N of step 4
	size, err := listset.MeasureEndpoints(c, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.acct.limits = []listset.ServerLimits{{Server: "s1", MaxAccountJWT: size.AccountBytes}}
	if ps := listset.SizeCheck(c, 0, f.acct.limits); len(ps) != 0 {
		t.Fatalf("the account must fit without revocations: %v", ps)
	}
	before := f.acct.token
	err = f.m.StepKeys(context.Background())
	var r *refusal
	if !errors.As(err, &r) {
		t.Fatalf("want a refusal, got %v", err)
	}
	for _, want := range []string{"nothing was changed", "account alice", "2 revocations", "limit", "mashctl endpoint delete", "policymigrate keys"} {
		if !strings.Contains(r.msg+r.next, want) {
			t.Errorf("refusal lacks %q:\n%s", want, r.msg)
		}
	}
	if f.acct.writes != 0 || f.acct.token != before {
		t.Error("the account was written")
	}
	if f.keys.created != 0 {
		t.Error("a key was created before the size check")
	}
	for _, l := range strings.Split(r.msg+"\n"+wrap("Next: ", r.next, "  "), "\n") {
		if len(l) > 79 {
			t.Errorf("line over 80 columns: %q", l)
		}
	}
}

func TestKeysRerunWritesNothing(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	if err := f.m.StepKeys(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.acct.writes != 1 {
		t.Fatalf("writes = %d after a re-run, want 1", f.acct.writes)
	}
	if !strings.Contains(f.out.String(), "already have their key") {
		t.Errorf("output:\n%s", f.out)
	}
}

// A delete or reissue that held the lock before this run is in the list the run signs (#2726).
func TestKeysReadsTheEndpointsUnderTheLock(t *testing.T) {
	gone := addrs[1]
	revoke := func(f *fixture) {
		k, now := f.oldKey(gone), time.Now()
		rec := f.issues.recs[k][0]
		rec.RevokedAt = now.UTC().Format(time.RFC3339)
		f.issues.recs[k] = append(f.issues.recs[k], rec)
		f.acct.revoke(map[string]time.Time{k: now})
	}
	t.Run("delete", func(t *testing.T) {
		f := newFixture(t)
		f.keys.before = func() { revoke(f) }
		if err := f.keyStep(); err != nil {
			t.Fatal(err)
		}
		ac, _ := jwt.DecodeAccountClaims(f.acct.token)
		for k := range ac.SigningKeys {
			if sc, _ := ac.SigningKeys.GetScope(k); sc != nil && sc.(*jwt.UserScope).Role == gone {
				t.Errorf("the deleted endpoint %s got a key", gone)
			}
		}
		if f.keys.created != 1 || f.pub(gone) != "" {
			t.Errorf("%d endpoint keys were made, want 1", f.keys.created)
		}
	})
	t.Run("reissue", func(t *testing.T) {
		f := newFixture(t)
		f.keys.before = func() {
			rec := f.issues.recs[f.oldKey(gone)][0]
			revoke(f)
			kp, _ := nkeys.CreateUser()
			rec.PublicKey, _ = kp.PublicKey()
			f.issues.recs[rec.PublicKey] = []store.Issued{rec}
		}
		if err := f.keyStep(); err != nil {
			t.Fatal(err)
		}
		// step 4 revokes the two current keys, and the replaced key's revocation stays
		if !strings.Contains(f.out.String(), "with the 3 revocations of step 4 counted") {
			t.Errorf("the new key was not counted:\n%s", f.out)
		}
	})
}

// ---- step 2 ----

func TestCredentialsIssuedAfterCurrentAndAfterRevocation(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	// the current credentials were issued this second; the phone's key also has the revocation that a finished renewal
	// leaves, a second earlier
	lk, pk := f.oldKey(addrs[0]), f.oldKey(addrs[1])
	f.issues.recs[lk][0].IssuedAt = now.UTC().Format(time.RFC3339)
	f.issues.recs[pk][0].IssuedAt = now.UTC().Format(time.RFC3339)
	f.acct.revoke(map[string]time.Time{pk: now.Add(-time.Second)})

	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		k := f.oldKey(a)
		ad, _ := sap.ParseAddress(a)
		b, err := os.ReadFile(filepath.Join(f.state, a+".jwt"))
		if err != nil {
			t.Fatal(err)
		}
		uc, err := jwt.DecodeUserClaims(strings.TrimSpace(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		if uc.Subject != k || uc.Name != a || uc.IssuerAccount != f.m.Account || uc.Issuer != f.pub(a) {
			t.Errorf("%s: wrong claims %+v", a, uc.ClaimsData)
		}
		if !uc.HasEmptyPermissions() {
			t.Errorf("%s: not a name-only (scoped) credential", a)
		}
		if uc.IssuedAt <= now.Unix() {
			t.Errorf("%s: iat %d not later than %d", a, uc.IssuedAt, now.Unix())
		}
		if f.newIat(a) != uc.IssuedAt {
			t.Errorf("%s: record %d, credential %d", a, f.newIat(a), uc.IssuedAt)
		}
		fi, _ := os.Stat(filepath.Join(f.state, a+".jwt"))
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("state file mode %o", fi.Mode().Perm())
		}
		h := f.issues.recs[k]
		if h[len(h)-1].Address != ad.Flat() || !slices.Contains(h[len(h)-1].Tags, resignedTag) {
			t.Errorf("%s: record not a marked revision of the same address", a)
		}
	}
}

// A key revoked at or after its newest recorded credential was given up: no new credential brings it back, as renew
// refuses it.
func TestCredentialsRefuseARevokedKey(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	pk := f.oldKey(addrs[len(addrs)-1]) // the last one checked: the first passes
	f.issues.recs[pk][0].IssuedAt = now.UTC().Format(time.RFC3339)
	f.acct.revoke(map[string]time.Time{pk: now})
	err := f.credStep()
	var r *refusal
	if !errors.As(err, &r) || !strings.Contains(r.msg, "was revoked") || !strings.Contains(r.msg, "nothing was changed") {
		t.Fatalf("%v", err)
	}
	if f.issues.records != 0 {
		t.Error("a credential was recorded")
	}
	if es, _ := os.ReadDir(f.state); len(es) > 0 {
		t.Error("a credential file was made before the checks passed")
	}
}

func TestCredentialsRerunIssuesNothing(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	n, first := f.issues.records, f.newIat(addrs[0])
	f.out.Reset()
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	if f.issues.records != n || f.newIat(addrs[0]) != first {
		t.Fatal("a re-run issued again")
	}
	if !strings.Contains(f.out.String(), "already issued") {
		t.Errorf("output:\n%s", f.out)
	}
}

func TestCredentialsRefuseTruncatedHistoryAndMissingKeys(t *testing.T) {
	f := newFixture(t)
	err := f.credStep()
	var r *refusal
	if !errors.As(err, &r) || !strings.Contains(r.msg, "step 1 is not done") || !strings.Contains(r.msg, "nothing was changed") {
		t.Fatalf("before step 1: %v", err)
	}
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	f.issues.truncated = true
	err = f.credStep()
	if !errors.As(err, &r) || !strings.Contains(r.msg, "cap") {
		t.Fatalf("truncated: %v", err)
	}
	f.issues.truncated, f.issues.pushedOut = false, true
	err = f.credStep()
	if !errors.As(err, &r) || !strings.Contains(r.msg, "holds entries the administrator did not") {
		t.Fatalf("pushed out: %v", err)
	}
	if f.issues.records != 0 {
		t.Error("a credential was recorded")
	}
	if es, _ := os.ReadDir(f.state); len(es) > 0 {
		t.Error("a credential file was made before the checks passed")
	}
}

// A key whose history would stop being provably complete with one more entry is not issued for, as renew refuses it
// (#2767).
func TestCredentialsRefuseNextUnprovableHistory(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	f.issues.nextUnprovable = f.oldKey(addrs[len(addrs)-1]) // the last one checked: the first passes
	err := f.credStep()
	var r *refusal
	if !errors.As(err, &r) || !strings.Contains(r.msg, "no room for another entry") || !strings.Contains(r.msg, "nothing was changed") {
		t.Fatalf("next unprovable: %v", err)
	}
	if f.issues.records != 0 {
		t.Error("a credential was recorded")
	}
	if es, _ := os.ReadDir(f.state); len(es) > 0 {
		t.Error("a credential file was made before the checks passed")
	}
}

// A full history whose newest entry carries the key's newest issue time is not refused, and the new credential is later
// than that time, also when the entry that had it was dropped (#2714).
func TestCredentialsFullCoveredHistory(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	f.issues.truncated = true
	newest := time.Now().Add(2 * time.Second).Truncate(time.Second)
	for _, a := range addrs {
		f.issues.recs[f.oldKey(a)][0].MaxIssuedAt = newest.UTC().Format(time.RFC3339)
	}
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		b, err := os.ReadFile(filepath.Join(f.state, a+".jwt"))
		if err != nil {
			t.Fatal(err)
		}
		uc, err := jwt.DecodeUserClaims(strings.TrimSpace(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		if uc.IssuedAt <= newest.Unix() {
			t.Errorf("%s: iat %d not later than the newest issue time %d", a, uc.IssuedAt, newest.Unix())
		}
		if got := f.newIat(a); got != uc.IssuedAt {
			t.Errorf("%s: record %d, credential %d", a, got, uc.IssuedAt)
		}
	}
}

// ---- step 3 ----

func TestDeliverModesAndOverwriteWarning(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "out")
	err := f.m.StepDeliver(ctx, out)
	var r *refusal
	if !errors.As(err, &r) || !strings.Contains(r.msg, "no new credential yet") {
		t.Fatalf("before credentials: %v", err)
	}
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	f.out.Reset()
	if err := f.m.StepDeliver(ctx, out); err != nil {
		t.Fatal(err)
	}
	di, _ := os.Stat(out)
	if di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %o", di.Mode().Perm())
	}
	for _, a := range addrs {
		fi, err := os.Stat(filepath.Join(out, a+".jwt"))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", a, fi, err)
		}
		b, _ := os.ReadFile(filepath.Join(out, a+".jwt"))
		if strings.Contains(f.out.String(), strings.TrimSpace(string(b))) {
			t.Error("a credential was printed")
		}
	}
	if strings.Contains(f.out.String(), "warning") {
		t.Errorf("warning on a fresh directory:\n%s", f.out)
	}
	f.out.Reset()
	if err := f.m.StepDeliver(ctx, out); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(f.out.String(), "was written over"); n != 2 {
		t.Errorf("warnings = %d, want 2:\n%s", n, f.out)
	}
	// a directory others can read is refused
	open := t.TempDir()
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.m.StepDeliver(ctx, open); err == nil || !strings.Contains(flat(err.Error()), "nothing was changed") {
		t.Errorf("open dir: %v", err)
	}
}

// ---- step 4 ----

func (f *fixture) connect(addr string, iat int64) apply.ConnzConn {
	return apply.ConnzConn{Key: f.oldKey(addr), IssuerKey: f.pub(addr), IssuedAt: iat}
}

func TestRevokeOnlyProvedKeysAtIatMinusOne(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	laptop, phone := addrs[0], addrs[1]
	// the laptop is on its new credential; the phone is connected on the old one (same key, other iat); one server
	// is incomplete and its connections do not count
	f.acct.conns = []apply.ConnzServer{
		{Name: "s1", Conns: []apply.ConnzConn{f.connect(laptop, f.newIat(laptop)), f.connect(phone, f.newIat(phone)-3600)}},
		{Name: "s2", Incomplete: "pages did not reconcile", Conns: []apply.ConnzConn{f.connect(phone, f.newIat(phone))}},
	}
	f.out.Reset()
	err := f.m.StepRevoke(ctx, nil)
	var r *refusal
	if !errors.As(err, &r) {
		t.Fatalf("want an unfinished refusal, got %v", err)
	}
	if len(f.rev.calls) != 1 || len(f.rev.calls[0]) != 1 {
		t.Fatalf("revoker calls = %v", f.rev.calls)
	}
	want := time.Unix(f.newIat(laptop)-1, 0).UTC()
	if got := f.rev.calls[0][f.oldKey(laptop)]; !got.Equal(want) {
		t.Errorf("revoked at %v, want iat-1 = %v", got, want)
	}
	if _, ok := f.rev.calls[0][f.oldKey(phone)]; ok {
		t.Error("an unproved key was revoked")
	}
	o := f.out.String()
	for _, w := range []string{phone, "not proved", "cannot connect until it does", "restart the"} {
		if !strings.Contains(o+r.msg, w) {
			t.Errorf("output lacks %q:\n%s%s", w, o, r.msg)
		}
	}
	if !strings.Contains(r.next, "-revoke-unproved "+phone) {
		t.Errorf("next step: %q", r.next)
	}
	// the revoked old credential is refused and the new one is not: old iat <= at < new iat
	ac, _ := jwt.DecodeAccountClaims(f.acct.token)
	if !ac.Revocations.IsRevoked(f.oldKey(laptop), time.Unix(f.newIat(laptop)-3600, 0)) ||
		ac.Revocations.IsRevoked(f.oldKey(laptop), time.Unix(f.newIat(laptop), 0)) {
		t.Error("the revocation time does not separate the old credential from the new one")
	}

	// named, the phone is revoked too
	f.rev.calls = nil
	if err := f.m.StepRevoke(ctx, []string{phone}); err != nil {
		t.Fatal(err)
	}
	if len(f.rev.calls) != 1 || len(f.rev.calls[0]) != 2 {
		t.Fatalf("calls = %v", f.rev.calls)
	}
	if !strings.Contains(f.out.String(), "CUTOFF") {
		t.Errorf("a revoked cutoff is not named:\n%s", f.out)
	}
}

func TestRevokeRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	if err := f.m.StepRevoke(ctx, nil); err == nil || !strings.Contains(err.Error(), "no endpoint has a new credential") {
		t.Fatalf("before credentials: %v", err)
	}
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	for _, named := range []string{"alice.home.nobody", "bob.work.desk"} {
		if err := f.m.StepRevoke(ctx, []string{named}); err == nil || !strings.Contains(flat(err.Error()), "nothing was changed") {
			t.Errorf("%s: %v", named, err)
		}
	}
	if len(f.rev.calls) != 0 {
		t.Error("revoked on a refusal")
	}
	// a revoker that fails leaves the endpoint to be finished by the same command
	f.acct.conns = []apply.ConnzServer{{Name: "s1", Conns: []apply.ConnzConn{f.connect(addrs[0], f.newIat(addrs[0]))}}}
	f.rev.fail = true
	err := f.m.StepRevoke(ctx, nil)
	var r *refusal
	if !errors.As(err, &r) || !r.changed || r.next != "policymigrate revoke" {
		t.Fatalf("failed revoke: %v", err)
	}
}

// A later revocation answers the same on every run, so the next step is a reissue of the endpoint that holds the key.
func TestRevokeLaterRevocationNamesReissue(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	phone := addrs[1]
	f.acct.conns = []apply.ConnzServer{{Name: "s1", Conns: []apply.ConnzConn{
		f.connect(addrs[0], f.newIat(addrs[0])), f.connect(phone, f.newIat(phone))}}}
	asked := time.Unix(f.newIat(phone)-1, 0).UTC()
	f.rev.err = &apply.LaterRevocationError{Key: f.oldKey(phone), Held: asked.Add(time.Hour), Asked: asked}
	err := f.m.StepRevoke(context.Background(), nil)
	var r *refusal
	if !errors.As(err, &r) {
		t.Fatalf("want a refusal, got %v", err)
	}
	if r.changed {
		t.Error("marked changed, but nothing was pushed")
	}
	if want := "mashctl endpoint reissue " + phone; r.next != want {
		t.Errorf("next step = %q, want %q", r.next, want)
	}
	msg := flat(r.msg)
	if strings.Contains(msg, "Run the same command again") {
		t.Errorf("offers a rerun: %s", msg)
	}
	for _, w := range []string{"later revocation of key " + f.oldKey(phone), "nothing was pushed", "--out", "policymigrate credentials"} {
		if !strings.Contains(msg, w) {
			t.Errorf("message lacks %q: %s", w, msg)
		}
	}
}

func TestRevokeAllProvedIsDone(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	var cs []apply.ConnzConn
	for _, a := range addrs {
		cs = append(cs, f.connect(a, f.newIat(a)))
	}
	f.acct.conns = []apply.ConnzServer{{Name: "s1", Conns: cs}}
	if err := f.m.StepRevoke(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.out.String(), "proved on 2 servers") || !strings.Contains(f.out.String(), "Done:") {
		t.Errorf("output:\n%s", f.out)
	}
	// run again: still fine and the same times
	if err := f.m.StepRevoke(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}

// A cutoff revoked by an earlier run, whose new credential is not yet seen, is not "left": its old credential no longer
// works, and the run says so instead of saying that it still does (found by the live run).
func TestRevokeAgainAfterNamedCutoffIsNotLeft(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	laptop, phone := addrs[0], addrs[1]
	f.acct.conns = []apply.ConnzServer{{Name: "s1", Conns: []apply.ConnzConn{f.connect(laptop, f.newIat(laptop))}}}
	if err := f.m.StepRevoke(ctx, []string{phone}); err != nil {
		t.Fatal(err)
	}
	f.rev.calls = nil
	f.out.Reset()
	if err := f.m.StepRevoke(ctx, nil); err != nil {
		t.Fatalf("second run: %v", err)
	}
	o := f.out.String()
	if !strings.Contains(o, "already revoked") || strings.Contains(o, "still work") || strings.Contains(o, "every new one works") {
		t.Errorf("output:\n%s", o)
	}
}

// ---- status ----

func TestStatusPerStep(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	row := func(a string) string {
		f.out.Reset()
		if err := f.m.StepStatus(ctx); err != nil {
			t.Fatal(err)
		}
		for _, l := range strings.Split(f.out.String(), "\n") {
			if len(l) > 79 {
				t.Errorf("line over 79 columns: %q", l)
			}
			if strings.HasPrefix(l, a+" ") {
				return strings.Join(strings.Fields(l)[1:], " ")
			}
		}
		t.Fatalf("no row for %s:\n%s", a, f.out)
		return ""
	}
	laptop := addrs[0]
	if got := row(laptop); got != "no no no no" {
		t.Errorf("start: %q", got)
	}
	if err := f.m.StepKeys(ctx); err != nil {
		t.Fatal(err)
	}
	if got := row(laptop); got != "yes no no no" {
		t.Errorf("after keys: %q", got)
	}
	if err := f.credStep(); err != nil {
		t.Fatal(err)
	}
	iat := f.newIat(laptop)
	if got, want := row(laptop), "yes "+itoa(iat)+" no no"; got != want {
		t.Errorf("after credentials: %q want %q", got, want)
	}
	f.acct.conns = []apply.ConnzServer{{Name: "s1", Conns: []apply.ConnzConn{f.connect(laptop, iat)}}}
	if got, want := row(laptop), "yes "+itoa(iat)+" yes no"; got != want {
		t.Errorf("seen: %q want %q", got, want)
	}
	f.acct.revoke(map[string]time.Time{f.oldKey(laptop): time.Unix(iat-1, 0)})
	if got, want := row(laptop), "yes "+itoa(iat)+" yes yes"; got != want {
		t.Errorf("revoked: %q want %q", got, want)
	}
	if got := row(addrs[1]); !strings.HasPrefix(got, "yes ") || !strings.HasSuffix(got, "no no") {
		t.Errorf("other endpoint: %q", got)
	}
}

func itoa(i int64) string { return strconv.FormatInt(i, 10) }

func flat(s string) string { return strings.Join(strings.Fields(s), " ") }

func TestKeysRetryAfterPartialWriteFinishes(t *testing.T) {
	f := newFixture(t)
	base := f.acct.token
	f.acct.failAt = 1
	if err := f.keyStep(); err == nil {
		t.Fatal("a write that reached one server must fail")
	}
	first := f.acct.held[0]
	// the retry pushes the same record, and every server ends on it
	f.acct.failAt = 0
	if err := f.keyStep(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if f.acct.token != first || f.acct.token == base || f.acct.held != nil {
		t.Fatal("the retry did not finish on the record the first run pushed")
	}
	if _, err := os.Stat(f.m.keysPath()); err == nil {
		t.Error("the kept record is still there after success")
	}
}

func TestKeysSplitNeitherBaseNorTargetIsRefused(t *testing.T) {
	f := newFixture(t)
	f.acct.failAt = 1
	_ = f.keyStep()
	other, _ := jwt.DecodeAccountClaims(f.acct.held[1])
	other.Name = "someone else" // a record that is neither the base nor the target
	tok, _ := other.Encode(f.acct.op)
	f.acct.held[1] = tok
	f.acct.failAt = 0
	if err := f.keyStep(); err == nil {
		t.Fatal("a split that is neither base nor target must be refused")
	}
	if f.acct.writes != 1 {
		t.Errorf("writes = %d, want 1 (nothing pushed on the refused retry)", f.acct.writes)
	}
}

// A record signed in the same second as the base shares its claims ID. It is still another record: the kept record is
// never pushed over it.
func TestKeysSplitWithTheBaseIDIsRefused(t *testing.T) {
	f := newFixture(t)
	base, _ := jwt.DecodeAccountClaims(f.acct.token)
	moved, _ := jwt.DecodeAccountClaims(f.acct.token)
	u, _ := nkeys.CreateUser()
	up, _ := u.PublicKey()
	moved.Revoke(up)
	var other string
	for range 1000 {
		a, _ := base.Encode(f.acct.op)
		b, _ := moved.Encode(f.acct.op)
		ca, _ := jwt.DecodeAccountClaims(a)
		cb, _ := jwt.DecodeAccountClaims(b)
		if ca.ID == cb.ID {
			f.acct.token, other = a, b
			break
		}
	}
	if other == "" {
		t.Fatal("two records never shared an ID")
	}
	f.acct.failAt = 1
	_ = f.keyStep()
	f.acct.held[1] = other
	f.acct.failAt = 0
	if err := f.keyStep(); err == nil {
		t.Fatal("a record with the base's ID and another revocation must be refused")
	}
	if f.acct.writes != 1 {
		t.Errorf("writes = %d, want 1 (nothing pushed on the refused retry)", f.acct.writes)
	}
}

// A resumed run that fails again keeps the base record's ID in the kept file, so a third run still finishes.
func TestKeysSecondPartialWriteStillResumes(t *testing.T) {
	f := newFixture(t)
	f.acct.failAt = 1
	if err := f.keyStep(); err == nil {
		t.Fatal("a write that reached one server must fail")
	}
	before, err := os.ReadFile(f.m.keysPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.keyStep(); err == nil {
		t.Fatal("a second write that reaches one server must fail again")
	}
	after, err := os.ReadFile(f.m.keysPath())
	if err != nil || string(after) != string(before) {
		t.Fatalf("a resumed run rewrote the kept record: %v", err)
	}
	f.acct.failAt = 0
	if err := f.keyStep(); err != nil {
		t.Fatalf("third run: %v", err)
	}
	if f.acct.held != nil {
		t.Fatal("the servers still disagree")
	}
}

// The base a push is compared with is the record the new one was signed from, also on a resumed run, and a changed
// record is answered as nothing pushed.
func TestKeysWriteGetsTheSigningBase(t *testing.T) {
	f := newFixture(t)
	var moved string
	f.acct.beforeSign = func() { // the record moves between the first read and the signing
		ac, _ := jwt.DecodeAccountClaims(f.acct.token)
		ac.Name = "renamed"
		moved, _ = ac.Encode(f.acct.op)
		f.acct.token = moved
	}
	f.acct.failAt = 1
	if err := f.keyStep(); err == nil {
		t.Fatal("a write that reached one server must fail")
	}
	f.acct.beforeSign = nil
	f.acct.failAt = 0
	f.acct.changed = true
	err := f.keyStep()
	var r *refusal
	if !errors.As(err, &r) || r.changed || !strings.Contains(flat(r.msg), "nothing was pushed") {
		t.Fatalf("err = %v, want a refusal that says nothing was pushed", err)
	}
	if len(f.acct.bases) != 2 || f.acct.bases[0] != moved || f.acct.bases[1] != moved {
		t.Fatal("a write was not given the record the new one was signed from")
	}
}
