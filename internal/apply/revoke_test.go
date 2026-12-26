package apply

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

func userKey(t *testing.T) string {
	t.Helper()
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	return pub
}

func revokedIn(t *testing.T, tok, user string) bool {
	t.Helper()
	c, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	_, ok := c.Revocations[user]
	return ok
}

var revokeAt = time.Unix(1_700_000_000, 0)

func TestRevokeUsersRevokesAndReadsBack(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	u1, u2 := userKey(t), userKey(t)
	res, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk, Now: func() time.Time { return revokeAt }}, []string{u2, u1, u1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Revoked) != 2 || len(res.Already) != 0 || res.Acked != 1 || !res.Complete || fk.pushes != 1 {
		t.Fatalf("%+v pushes %d", res, fk.pushes)
	}
	c, _ := jwt.DecodeAccountClaims(fk.token)
	if c.Revocations[u1] != revokeAt.Unix() || !revokedIn(t, fk.token, u2) {
		t.Fatalf("revocations %v", c.Revocations)
	}
	if !c.Revocations.IsRevoked(u1, revokeAt.Add(-time.Hour)) || c.Revocations.IsRevoked(u1, revokeAt.Add(time.Hour)) {
		t.Fatal("revocation time")
	}
}

func TestRevokeUsersIdempotentPushesNothing(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	u := userKey(t)
	p := RevokeParams{Keys: ks, Resolver: fk, Now: func() time.Time { return revokeAt }}
	if _, err := RevokeUsers(context.Background(), p, []string{u}); err != nil {
		t.Fatal(err)
	}
	// a call in the same second, or earlier, never lowers or moves the revocation
	p.Now = func() time.Time { return revokeAt.Add(500 * time.Millisecond) }
	res, err := RevokeUsers(context.Background(), p, []string{u})
	if err != nil || fk.pushes != 2 || len(res.Already) != 1 || res.Already[0] != u || len(res.Revoked) != 0 || !res.Complete || res.Acked != 1 {
		t.Fatalf("%+v %v pushes %d", res, err, fk.pushes)
	}
	if fk.lastPush != fk.token {
		t.Fatal("the already-revoked call must push the unchanged current token")
	}
	if c, _ := jwt.DecodeAccountClaims(fk.token); c.Revocations[u] != revokeAt.Unix() {
		t.Fatal("revocation time changed")
	}
}

func TestRevokeUsersAlreadyRevokedNeedsAcks(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	u := userKey(t)
	p := RevokeParams{Keys: ks, Resolver: fk, VerifyTries: 2, VerifyWait: 1, Now: func() time.Time { return revokeAt }}
	if _, err := RevokeUsers(context.Background(), p, []string{u}); err != nil {
		t.Fatal(err)
	}
	before := fk.token
	// a retry where a server does not acknowledge is not a success, though the resolver already holds the revocation
	fk.pushErr = errors.New("no server answered the claims update in time")
	res, err := RevokeUsers(context.Background(), p, []string{u})
	if !errors.Is(err, ErrNotConfirmed) || len(res.Already) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	fk.pushErr = nil
	fk.servers = ServerSet{Names: []string{"s1"}, Expected: 2}
	pushes := fk.pushes
	if _, err := RevokeUsers(context.Background(), p, []string{u}); err == nil || !strings.Contains(err.Error(), "refusing") || fk.pushes != pushes {
		t.Fatalf("incomplete set: %v", err)
	}
	if fk.token != before {
		t.Fatal("the token was re-signed")
	}
}

func TestRevokeUsersInvalidKeyBeforeAnyIO(t *testing.T) {
	ks, fk := setup(t)
	good := userKey(t)
	acct, _ := nkeys.CreateAccount()
	apub, _ := acct.PublicKey()
	for _, bad := range []string{"", "notakey", apub} {
		_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: &countFake{fake: fk}}, []string{good, bad})
		if err == nil || !strings.Contains(err.Error(), "not a NATS user public key") || !strings.Contains(err.Error(), `"`+bad+`"`) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if _, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: &countFake{fake: fk}}, nil); err == nil {
		t.Fatal("empty list accepted")
	}
	if fk.lookups != 0 || fk.pushes != 0 {
		t.Fatalf("I/O happened: lookups %d pushes %d", fk.lookups, fk.pushes)
	}
}

// countFake counts lookups on the shared fake.
type countFake struct{ *fake }

func (c *countFake) LookupAll(ctx context.Context, a string, n int) ([]string, error) {
	c.fake.mu.Lock()
	c.fake.lookups++
	c.fake.mu.Unlock()
	return c.fake.LookupAll(ctx, a, n)
}

func TestRevokeUsersRefusesSubjectMismatch(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	other, _ := nkeys.CreateAccount()
	opub, _ := other.PublicKey()
	tok, err := jwt.NewAccountClaims(opub).Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	fk.token = tok
	_, err = RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)})
	if err == nil || !strings.Contains(err.Error(), "not ") || fk.pushes != 0 {
		t.Fatalf("%v pushes %d", err, fk.pushes)
	}
}

func TestRevokeUsersNotAckedIsNotConfirmed(t *testing.T) {
	cases := []struct {
		name string
		fk   func(*fake)
		want string
	}{
		{"no ack", func(f *fake) { f.pushErr = errors.New("no server answered the claims update in time") }, "not acknowledged"},
		{"refused", func(f *fake) { f.acks = []ServerAck{{Server: "s1", Code: 500, Message: "boom"}} }, "refused by s1: code 500 boom"},
		{"acked but the resolver shows the old claims", func(f *fake) { f.acks = []ServerAck{{Server: "s1", Code: 200}} }, "could not prove the update on 1 of 1 servers: s1 (has not loaded the account, and a stored record is not the pushed one)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ks, fk := setup(t)
			tc.fk(fk)
			u := userKey(t)
			_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk, VerifyTries: 2, VerifyWait: 1}, []string{u})
			if !errors.Is(err, ErrNotConfirmed) || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "safe") {
				t.Fatalf("%v", err)
			}
			if revokedIn(t, fk.token, u) {
				t.Fatal("the revocation is assumed on the resolver")
			}
		})
	}
}

// Every server says OK and goes on applying the record from before: the message names the likely cause, the repair
// and the restart not to do, and does not call a rerun safe (#2917). The servers keep the pushed record stored, so
// the reruns, for the same key and for another, are built from it and say the same.
func TestRevokeUsersNoServerAppliedNamesTheKey(t *testing.T) {
	ks, fk := setup(t)
	fk.acks = []ServerAck{{Server: "s1", Code: 200}}
	fk.applied = map[string]Applied{"s1": {Name: "s1", JWT: fk.token}}
	fk.storePush = true
	// The stored copy must be newer than the applied one, and a record's time is in whole seconds.
	time.Sleep(1100 * time.Millisecond)
	first := userKey(t)
	for i, user := range []string{first, first, userKey(t)} {
		_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk, VerifyTries: 2, VerifyWait: 1}, []string{user})
		if !errors.Is(err, ErrNotConfirmed) {
			t.Fatal(i, err)
		}
		if !Unapplied(err) {
			t.Error(i, "not marked")
		}
		for _, want := range []string{"no server applied it", "operator key", "Do not restart a server", "then run again"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("run %d: %q not in %v", i, want, err)
			}
		}
		if strings.Contains(err.Error(), "safe") {
			t.Error(i, err)
		}
	}
}

// Servers that applied different records at the read and all apply the base by the read-back still say that none
// applied the push.
func TestRevokeUsersServersThatConvergeOnTheBaseAreDiagnosed(t *testing.T) {
	ks, fk := setup(t)
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Servers: []ServerRef{{ID: "s1", Name: "s1"}, {ID: "s2", Name: "s2"}}}
	fk.acks = []ServerAck{{Server: "s1", Code: 200}, {Server: "s2", Code: 200}}
	older := fk.token
	time.Sleep(1100 * time.Millisecond) // a record's time is in whole seconds
	fk.applyPush, fk.storePush = false, true
	fk.applied = map[string]Applied{"s1": {Name: "s1", JWT: older}, "s2": {Name: "s2", JWT: older}}
	if _, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk, VerifyTries: 1, VerifyWait: 1}, []string{userKey(t)}); err == nil {
		t.Fatal("the fixture's first push was applied")
	}
	r := &converging{fake: fk, older: older, base: fk.token, pushes: fk.pushes}
	time.Sleep(1100 * time.Millisecond)
	_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: r, VerifyTries: 2, VerifyWait: 1}, []string{userKey(t)})
	if !errors.Is(err, ErrNotConfirmed) || !Unapplied(err) || strings.Contains(err.Error(), "safe") {
		t.Fatalf("%v", err)
	}
}

// converging has s1 apply base and s2 older until the next push, then both apply base.
type converging struct {
	*fake
	older, base string
	pushes      int
}

func (c *converging) AppliedAll(context.Context, string) (map[string]Applied, error) {
	c.fake.mu.Lock()
	defer c.fake.mu.Unlock()
	s2 := c.older
	if c.fake.pushes > c.pushes {
		s2 = c.base
	}
	return map[string]Applied{"s1": {Name: "s1", JWT: c.base}, "s2": {Name: "s2", JWT: s2}}, nil
}

// A last read that fails says nothing of what the servers apply now: the diagnosis of an earlier try is not given.
func TestRevokeUsersFailedReadBackIsNotDiagnosed(t *testing.T) {
	ks, fk := setup(t)
	fk.acks = []ServerAck{{Server: "s1", Code: 200}}
	fk.applied = map[string]Applied{"s1": {Name: "s1", JWT: fk.token}}
	r := &lateFail{fake: fk}
	_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: r, VerifyTries: 2, VerifyWait: 1}, []string{userKey(t)})
	if !errors.Is(err, ErrNotConfirmed) || Unapplied(err) || !strings.Contains(err.Error(), "could not be read back") {
		t.Fatalf("%v", err)
	}
}

// lateFail fails every read of the applied records after the first one that follows the push.
type lateFail struct {
	*fake
	after int
}

func (l *lateFail) AppliedAll(ctx context.Context, a string) (map[string]Applied, error) {
	l.fake.mu.Lock()
	pushed := l.fake.pushes > 0
	l.fake.mu.Unlock()
	if pushed {
		if l.after++; l.after > 1 {
			return nil, errors.New("timed out")
		}
	}
	return l.fake.AppliedAll(ctx, a)
}

// readCount counts every read of the servers and notes how many there were when the push came.
type readCount struct {
	*fake
	reads  atomic.Int64 // the servers are read in parallel
	atPush int64
}

func (c *readCount) Lookup(ctx context.Context, a string) (string, error) {
	c.reads.Add(1)
	return c.fake.Lookup(ctx, a)
}

func (c *readCount) LookupAll(ctx context.Context, a string, n int) ([]string, error) {
	c.reads.Add(1)
	return c.fake.LookupAll(ctx, a, n)
}

func (c *readCount) AppliedAll(ctx context.Context, a string) (map[string]Applied, error) {
	c.reads.Add(1)
	return c.fake.AppliedAll(ctx, a)
}

func (c *readCount) Servers(ctx context.Context) (ServerSet, error) {
	c.reads.Add(1)
	return c.fake.Servers(ctx)
}

func (c *readCount) Push(ctx context.Context, tok string, expect []string) ([]ServerAck, error) {
	c.atPush = c.reads.Load()
	return c.fake.Push(ctx, tok, expect)
}

// The caller's check runs once, after the last read and before the push. Its error stops the call with nothing pushed,
// so it is not an ErrNotConfirmed. That holds too when every key is revoked already and the record is only sent again.
func TestRevokeUsersCheckRightBeforeThePush(t *testing.T) {
	lost := errors.New("the lock was lost")
	for _, again := range []bool{false, true} {
		ks, fk := setup(t)
		fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
		u := userKey(t)
		rc := &readCount{fake: fk}
		p := RevokeParams{Keys: ks, Resolver: rc, Now: func() time.Time { return revokeAt }}
		if again {
			if _, err := RevokeUsers(context.Background(), p, []string{u}); err != nil {
				t.Fatal(err)
			}
		}
		before, pushes := fk.token, fk.pushes
		answer, calls, reads := lost, 0, int64(0)
		p.Check = func(context.Context) error {
			calls++
			reads = rc.reads.Load()
			if fk.pushes != pushes {
				t.Errorf("already sent %v: the check ran after the push", again)
			}
			return answer
		}
		_, err := RevokeUsers(context.Background(), p, []string{u})
		if !errors.Is(err, lost) || errors.Is(err, ErrNotConfirmed) || calls != 1 {
			t.Errorf("already sent %v: %v, %d checks", again, err, calls)
		}
		if fk.pushes != pushes || fk.token != before || rc.reads.Load() != reads {
			t.Errorf("already sent %v: %d pushes, %d reads after the check", again, fk.pushes-pushes, rc.reads.Load()-reads)
		}
		answer = nil
		if _, err := RevokeUsers(context.Background(), p, []string{u}); err != nil || fk.pushes != pushes+1 || !revokedIn(t, fk.token, u) {
			t.Errorf("already sent %v: with the lock held: %v, %d pushes", again, err, fk.pushes-pushes)
		}
		if reads == 0 || rc.atPush != reads {
			t.Errorf("already sent %v: %d reads at the check, %d at the push", again, reads, rc.atPush)
		}
	}
}

// changing swaps the stored token once, on the second LookupAll, to model another writer.
type changing struct {
	*fake
	swap  string
	swap2 string
	calls int
}

func (c *changing) LookupAll(ctx context.Context, a string, n int) ([]string, error) {
	c.fake.mu.Lock()
	c.calls++
	if c.calls == 2 || (c.swap2 != "" && c.calls == 4) {
		if c.calls == 2 {
			c.fake.token = c.swap
		} else {
			c.fake.token = c.swap2
		}
	}
	c.fake.mu.Unlock()
	return c.fake.LookupAll(ctx, a, n)
}

func TestRevokeUsersRetriesOnceWhenJWTChanges(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	op, _, _ := ks.Operator()
	_, apub, _ := ks.Account()
	cl, _ := jwt.DecodeAccountClaims(fk.token)
	pp := userKey(t) // another writer revokes a different user
	cl.Revocations = jwt.RevocationList{}
	cl.Revocations.Revoke(pp, revokeAt)
	swap, err := cl.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	_ = apub
	ch := &changing{fake: fk, swap: swap}
	u := userKey(t)
	res, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: ch}, []string{u})
	if err != nil || len(res.Revoked) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	got, _ := jwt.DecodeAccountClaims(fk.token)
	if _, ok := got.Revocations[pp]; !ok || !revokedIn(t, fk.token, u) {
		t.Fatal("the push lost the other writer's change or the revocation")
	}
	if fk.pushes != 1 {
		t.Fatalf("pushes %d", fk.pushes)
	}
}

func TestRevokeUsersGivesUpAfterTwoChanges(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	mk := func() string {
		cl, _ := jwt.DecodeAccountClaims(fk.token)
		cl.Tags.Add(userKey(t))
		tok, err := cl.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	ch := &changing{fake: fk, swap: mk(), swap2: mk()}
	_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: ch}, []string{userKey(t)})
	if err == nil || !strings.Contains(err.Error(), "changed twice") || fk.pushes != 0 {
		t.Fatalf("%v pushes %d", err, fk.pushes)
	}
}

func TestRevokeUsersRaisesAnOlderRevocation(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	u := userKey(t)
	p := RevokeParams{Keys: ks, Resolver: fk, Now: func() time.Time { return revokeAt }}
	if _, err := RevokeUsers(context.Background(), p, []string{u}); err != nil {
		t.Fatal(err)
	}
	first := fk.token
	t2 := revokeAt.Add(time.Hour)
	p.Now = func() time.Time { return t2 }
	res, err := RevokeUsers(context.Background(), p, []string{u})
	if err != nil || fk.pushes != 2 || len(res.Revoked) != 1 || len(res.Raised) != 1 || len(res.Already) != 0 || !res.Complete {
		t.Fatalf("%+v %v pushes %d", res, err, fk.pushes)
	}
	if fk.token == first {
		t.Fatal("a raised revocation must push a new token")
	}
	if c, _ := jwt.DecodeAccountClaims(fk.token); c.Revocations[u] != t2.Unix() {
		t.Fatalf("revocation time %d, want %d", c.Revocations[u], t2.Unix())
	}
}

func TestRevokeUsersNeverLowersAndResendsUnchanged(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	u := userKey(t)
	late := revokeAt.Add(time.Hour)
	p := RevokeParams{Keys: ks, Resolver: fk, Now: func() time.Time { return late }}
	if _, err := RevokeUsers(context.Background(), p, []string{u}); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{revokeAt, late} {
		at := at
		p.Now = func() time.Time { return at }
		res, err := RevokeUsers(context.Background(), p, []string{u})
		if err != nil || len(res.Already) != 1 || len(res.Revoked) != 0 || len(res.Raised) != 0 {
			t.Fatalf("at %v: %+v %v", at, res, err)
		}
		if fk.lastPush != fk.token {
			t.Fatal("must re-send the unchanged token")
		}
		if c, _ := jwt.DecodeAccountClaims(fk.token); c.Revocations[u] != late.Unix() {
			t.Fatal("revocation was lowered")
		}
	}
}

func TestRevokeUsersRefusesForeignIssuer(t *testing.T) {
	ks, fk := setup(t)
	foreign, _ := nkeys.CreateOperator()
	resolverToken(t, fk, ks, foreign, nil)
	before := fk.token
	_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)})
	if err == nil || !strings.Contains(err.Error(), "not an accepted issuer") || !strings.Contains(err.Error(), pubOf(t, foreign)) || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("%v", err)
	}
	if fk.pushes != 0 || fk.token != before {
		t.Fatal("something was pushed")
	}
}

func TestRevokeUsersAcceptsAnOperatorSigningKeyIssuer(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	sk, _ := nkeys.CreateOperator()
	resolverToken(t, fk, ks, sk, nil)
	u := userKey(t)
	if _, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{u}); err == nil {
		t.Fatal("an undeclared signing key must be refused")
	}
	if _, err := ks.InstallOperatorJWT(operatorJWT(t, ks, pubOf(t, sk))); err != nil {
		t.Fatal(err)
	}
	if _, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{u}); err != nil {
		t.Fatal(err)
	}
	if !revokedIn(t, fk.token, u) {
		t.Fatal("not revoked")
	}
}

// launder is a resolver that, once something was pushed, answers with a JWT issued by a foreign key.
type launder struct {
	*fake
	foreign string
}

func (l *launder) LookupAll(ctx context.Context, a string, n int) ([]string, error) {
	toks, err := l.fake.LookupAll(ctx, a, n)
	l.fake.mu.Lock()
	pushed := l.fake.pushes > 0
	l.fake.mu.Unlock()
	if pushed {
		return []string{l.foreign}, err
	}
	return toks, err
}

func TestRevokeUsersReadBackVerifiesTheIssuer(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	u := userKey(t)
	// a foreign-issued JWT that does show the revocation: the read-back must still not accept it
	foreign, _ := nkeys.CreateOperator()
	cl, _ := jwt.DecodeAccountClaims(fk.token)
	cl.Revocations = jwt.RevocationList{}
	cl.Revocations.Revoke(u, revokeAt)
	ftok, err := cl.Encode(foreign)
	if err != nil {
		t.Fatal(err)
	}
	r := &launder{fake: fk, foreign: ftok}
	_, err = RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: r, VerifyTries: 1, Now: func() time.Time { return revokeAt }}, []string{u})
	if !errors.Is(err, ErrNotConfirmed) || !strings.Contains(err.Error(), "a stored record is not the pushed one") {
		t.Fatalf("%v", err)
	}
}

// Fewer lookup replies than known servers refuse the revoke before anything is pushed: the silent server may hold a
// newer copy (with an earlier revocation) than the one the revoke would build from.
func TestRevokeRefusesShortLookupAndIncompleteSet(t *testing.T) {
	ks, fk := setup(t)
	fk.servers = ServerSet{Names: []string{"s1", "s2", "s3"}, Expected: 3}
	fk.acks = []ServerAck{{Server: "s1", Code: 200}, {Server: "s2", Code: 200}, {Server: "s3", Code: 200}}
	fk.applyPush = true
	fk.all = []string{fk.token, fk.token}
	u := userKey(t)
	_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk, VerifyTries: 1, VerifyWait: 1}, []string{u})
	if err == nil || !strings.Contains(err.Error(), "only 2 of 3 servers answered the account lookup; mashctl will not write") || fk.pushes != 0 {
		t.Fatalf("%v pushes %d", err, fk.pushes)
	}
	fk.all = nil
	fk.servers = ServerSet{Names: []string{"s1"}, Expected: 2}
	if _, err = RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk, VerifyTries: 1, VerifyWait: 1}, []string{u}); err == nil || !strings.Contains(err.Error(), "server set could not be verified") || fk.pushes != 0 {
		t.Fatalf("incomplete: %v pushes %d", err, fk.pushes)
	}
	fk.servers = ServerSet{Names: []string{"s1", "s2", "s3"}, Expected: 3}
	if _, err = RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk, VerifyTries: 1, VerifyWait: 1}, []string{u}); err != nil || fk.pushes != 1 {
		t.Fatalf("complete: %v pushes %d", err, fk.pushes)
	}
}

func revocationsOf(t *testing.T, tok string) jwt.RevocationList {
	t.Helper()
	c, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return c.Revocations
}

func TestRevokeUsersAtStampsPerKey(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	u1, u2, u3 := userKey(t), userKey(t), userKey(t)
	at1, at2 := revokeAt.Add(-time.Second), revokeAt.Add(90*time.Second)
	p := RevokeParams{Keys: ks, Resolver: fk, Now: func() time.Time { return revokeAt }, At: map[string]time.Time{u1: at1, u2: at2}}
	res, err := RevokeUsers(context.Background(), p, []string{u1, u2, u3})
	if err != nil || len(res.Revoked) != 3 || len(res.Already) != 0 || len(res.Raised) != 0 || !res.Complete || fk.pushes != 1 {
		t.Fatalf("%+v %v pushes %d", res, err, fk.pushes)
	}
	r := revocationsOf(t, fk.token)
	if r[u1] != at1.Unix() || r[u2] != at2.Unix() || r[u3] != revokeAt.Unix() {
		t.Fatalf("revocations %v", r)
	}
}

func TestRevokeUsersAtRaisesAndNeverLowers(t *testing.T) {
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	up, down := userKey(t), userKey(t)
	p := RevokeParams{Keys: ks, Resolver: fk, Now: func() time.Time { return revokeAt }}
	if _, err := RevokeUsers(context.Background(), p, []string{up, down}); err != nil {
		t.Fatal(err)
	}
	hi := revokeAt.Add(time.Hour)
	p.At = map[string]time.Time{up: hi, down: revokeAt}
	res, err := RevokeUsers(context.Background(), p, []string{up, down})
	if err != nil || len(res.Revoked) != 1 || res.Revoked[0] != up || len(res.Raised) != 1 || res.Raised[0] != up || len(res.Already) != 1 || res.Already[0] != down {
		t.Fatalf("%+v %v", res, err)
	}
	r := revocationsOf(t, fk.token)
	if r[up] != hi.Unix() || r[down] != revokeAt.Unix() {
		t.Fatalf("revocations %v", r)
	}
}

func TestRevokeUsersBadAtRefusedBeforeAnyPush(t *testing.T) {
	ks, fk := setup(t)
	u, other := userKey(t), userKey(t)
	for name, at := range map[string]map[string]time.Time{
		"not in users": {other: revokeAt},
		"zero time":    {u: {}},
	} {
		_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: &countFake{fake: fk}, At: at}, []string{u})
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	if fk.lookups != 0 || fk.pushes != 0 {
		t.Fatalf("I/O happened: lookups %d pushes %d", fk.lookups, fk.pushes)
	}
}

// rereadFake answers the first stored-copy lookup with first and every later one with then; with after set, only the
// second with then and those past it with after.
type rereadFake struct {
	*fake
	first, then []string
	after       []string
	reads       int
}

func (r *rereadFake) LookupAll(context.Context, string, int) ([]string, error) {
	r.reads++
	if r.reads == 1 {
		return r.first, nil
	}
	if r.reads > 2 && r.after != nil {
		return r.after, nil
	}
	return r.then, nil
}

// The library lists a post-quantum user key under its ID, so it is looked up there.
func TestRevocationOfAPostQuantumKey(t *testing.T) {
	kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	c := &jwt.AccountClaims{}
	c.Revocations = jwt.RevocationList{}
	c.Revocations.Revoke(pub, revokeAt)
	if got, ok := revocationOf(c, pub); !ok || got != revokeAt.Unix() {
		t.Fatalf("got %d, %v", got, ok)
	}
	if got := revocationTimes([]*jwt.AccountClaims{c}, pub); !got.Any || !got.Own {
		t.Errorf("times %+v", got)
	}
	// A revoke finds the existing entry: at the same time the key is revoked already, at a later one it is raised.
	ks, fk := setup(t)
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	now := revokeAt
	p := RevokeParams{Keys: ks, Resolver: fk, Now: func() time.Time { return now }}
	if _, err := RevokeUsers(context.Background(), p, []string{pub}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		later           time.Duration
		already, raised int
	}{{0, 1, 0}, {time.Minute, 0, 1}} {
		now = revokeAt.Add(want.later)
		res, err := RevokeUsers(context.Background(), p, []string{pub})
		if err != nil || len(res.Already) != want.already || len(res.Raised) != want.raised {
			t.Errorf("%v later: %+v, %v", want.later, res, err)
		}
	}
}

// A push is written from the newest copy, so a later revocation that only another copy holds would be lost: with a time
// for the key in At the call is refused before the push.
func TestRevokeUsersAtRefusesALaterRevocationInAnyCopy(t *testing.T) {
	const at = 1_700_000_000
	later := time.Unix(at+10, 0)
	for _, c := range []struct {
		name  string
		entry string // the key of the entry in the other copy: "" for the revoked user key
		where string // which copy holds it
	}{
		{"older stored copy", "", "stored"},
		{"older stored copy, account-wide", jwt.All, "stored"},
		{"the base itself", "", "base"},
		{"a record a server applies", "", "applied"},
		{"only the first read", "", "first"},
		{"only the read before the push", "", "reread"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ks, op, acct := baseEnv(t)
			_, fk := setup(t)
			u := userKey(t)
			entry := c.entry
			if entry == "" {
				entry = u
			}
			revoking := jwt.NewAccountClaims(acct)
			revoking.Revocations = jwt.RevocationList{}
			revoking.Revocations.Revoke(entry, later)
			older := tokenAt(t, op, revoking, 1000)
			plain := tokenAt(t, op, jwt.NewAccountClaims(acct), 2000)
			fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
			fk.acks = []ServerAck{{Server: "s1", Code: 200}, {Server: "s2", Code: 200}}
			fk.applyPush = true
			fk.token, fk.all = plain, []string{plain, plain}
			var r Resolver = fk
			switch c.where {
			case "stored":
				fk.all = []string{plain, older}
			case "base":
				base := tokenAt(t, op, revoking, 3000)
				fk.token, fk.all = base, []string{base, base}
			case "applied":
				fk.applied = map[string]Applied{"s1": {Name: "s1", JWT: older}, "s2": {Name: "s2", NotLoaded: true}}
			case "first":
				r = &rereadFake{fake: fk, first: []string{plain, older}, then: []string{plain, plain}}
			case "reread":
				r = &rereadFake{fake: fk, first: []string{plain, plain}, then: []string{plain, older}}
			}
			p := RevokeParams{Keys: ks, Resolver: r, Servers: 2, VerifyTries: 1, VerifyWait: 1, At: map[string]time.Time{u: time.Unix(at, 0)}}
			_, err := RevokeUsers(context.Background(), p, []string{u})
			var lr *LaterRevocationError
			if !errors.As(err, &lr) || lr.Key != u || lr.Held.Unix() != later.Unix() || lr.Asked.Unix() != at || fk.pushes != 0 {
				t.Fatalf("got %v, %d pushes", err, fk.pushes)
			}
			for _, want := range []string{"later revocation of key " + u, isoTime(later.Unix()), "nothing was pushed"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("no %q in %q", want, err)
				}
			}
		})
	}
}

// An entry at the time asked for is what a run that reached only some servers left: running it again must work. A key
// with no time in At is revoked now, or at the later time an older copy holds.
func TestRevokeUsersAtAllowsAnEqualTimeAndKeysWithoutOne(t *testing.T) {
	const at = 1_700_000_000
	for name, c := range map[string]struct {
		held   int64
		withAt bool
	}{
		"equal time":                    {at, true},
		"no time, later in an old copy": {revokeAt.Unix() + 10, false},
	} {
		t.Run(name, func(t *testing.T) {
			ks, op, acct := baseEnv(t)
			_, fk := setup(t)
			u := userKey(t)
			revoking := jwt.NewAccountClaims(acct)
			revoking.Revocations = jwt.RevocationList{}
			revoking.Revocations.Revoke(u, time.Unix(c.held, 0))
			older := tokenAt(t, op, revoking, 1000)
			plain := tokenAt(t, op, jwt.NewAccountClaims(acct), 2000)
			fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
			fk.token, fk.all = plain, []string{plain, older}
			p := RevokeParams{Keys: ks, Resolver: fk, Servers: 2, VerifyTries: 1, VerifyWait: 1, Now: func() time.Time { return revokeAt }}
			want := c.held // a later entry of an old copy is carried
			if c.withAt {
				p.At, want = map[string]time.Time{u: time.Unix(at, 0)}, at
			}
			// The fake acknowledges nothing: the push happens and is not confirmed.
			_, err := RevokeUsers(context.Background(), p, []string{u})
			if !errors.Is(err, ErrNotConfirmed) || fk.pushes != 1 || revocationsOf(t, fk.lastPush)[u] != want {
				t.Fatalf("got %v, %d pushes", err, fk.pushes)
			}
		})
	}
}

// A revocation held only by another copy is in the record the next revocation signs, at its latest time. From a copy
// an unaccepted key signed only the revocations are taken; a copy for another account gives nothing.
func TestRevokeUsersCarriesRevocationsOfOtherCopies(t *testing.T) {
	for _, c := range []struct {
		name    string
		where   string
		foreign bool // signed by a key that is not an accepted issuer
		account bool // the copy is for another account
		already bool // the key asked for is revoked already in the base
		theirs  bool // the other copy revokes the key asked for too: it is not revoked already
		raised  bool // the base revokes it already and the other copy later: it is raised, not revoked already
	}{
		{name: "older stored copy", where: "stored"},
		{name: "older applied record", where: "applied"},
		{name: "wrong-key stored copy", where: "stored", foreign: true},
		{name: "only the read before the push", where: "reread"},
		{name: "nothing new to revoke", where: "stored", already: true},
		{name: "gone at the second try", where: "gone"},
		{name: "only the other copy revokes the key asked for", where: "stored", theirs: true},
		{name: "another account", where: "stored", foreign: true, account: true},
		{name: "the other copy raises the revoked key", where: "stored", already: true, raised: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ks, op, acct := baseEnv(t)
			_, fk := setup(t)
			u, lost := userKey(t), userKey(t)
			held := revokeAt.Add(-time.Hour)
			sub := acct
			if c.account {
				kp, err := nkeys.CreateAccount()
				if err != nil {
					t.Fatal(err)
				}
				sub, _ = kp.PublicKey()
			}
			signer := op
			if c.foreign {
				kp, err := nkeys.CreateOperator()
				if err != nil {
					t.Fatal(err)
				}
				signer = kp
			}
			revoking := jwt.NewAccountClaims(sub)
			revoking.Name = "other"
			revoking.Revocations = jwt.RevocationList{}
			revoking.Revocations.Revoke(lost, held)
			if c.theirs {
				revoking.Revocations.Revoke(u, revokeAt)
			}
			if c.raised {
				revoking.Revocations.Revoke(u, revokeAt.Add(time.Hour))
			}
			other := tokenAt(t, signer, revoking, 1000)
			base := jwt.NewAccountClaims(acct)
			if c.already {
				base.Revocations = jwt.RevocationList{}
				base.Revocations.Revoke(u, revokeAt)
			}
			plain := tokenAt(t, op, base, 2000)
			fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
			fk.token, fk.all = plain, []string{plain, plain}
			var r Resolver = fk
			switch c.where {
			case "stored":
				fk.all = []string{plain, other}
			case "applied":
				fk.applied = map[string]Applied{"s1": {Name: "s1", JWT: other}, "s2": {Name: "s2", NotLoaded: true}}
			case "gone":
				// The record moves on before the push, and the second try no longer reads the copy.
				moved := jwt.NewAccountClaims(acct)
				moved.Name = "moved"
				newer := tokenAt(t, op, moved, 3000)
				r = &rereadFake{fake: fk, first: []string{plain, other}, then: []string{newer, newer}}
			case "reread":
				r = &rereadFake{fake: fk, first: []string{plain, plain}, then: []string{plain, other}, after: []string{plain, plain}}
			}
			p := RevokeParams{Keys: ks, Resolver: r, Servers: 2, VerifyTries: 1, VerifyWait: 1, Now: func() time.Time { return revokeAt }}
			// The fake acknowledges nothing: the push happens and is not confirmed.
			res, err := RevokeUsers(context.Background(), p, []string{u})
			already, mine := c.already && !c.raised, revokeAt.Unix()
			if c.raised {
				mine = revokeAt.Add(time.Hour).Unix()
			}
			if (len(res.Already) == 1) != already || (len(res.Revoked) == 1) == already || (len(res.Raised) == 1) != c.raised {
				t.Fatalf("revoked %v, already %v, raised %v", res.Revoked, res.Already, res.Raised)
			}
			if !errors.Is(err, ErrNotConfirmed) || fk.pushes != 1 {
				t.Fatalf("got %v, %d pushes", err, fk.pushes)
			}
			got, err := jwt.DecodeAccountClaims(fk.lastPush)
			if err != nil {
				t.Fatal(err)
			}
			want := held.Unix()
			if c.account {
				want = 0
			}
			if got.Revocations[lost] != want || got.Revocations[u] != mine || got.Name == "other" || (c.where == "gone" && got.Name != "moved") {
				t.Fatalf("revocations %v, name %q", got.Revocations, got.Name)
			}
		})
	}
}

// A revocation that takes the account record over the library's cap is refused in the words the local check used
// before the library refused to encode it (#2578).
func TestRevokeUsersOverTheCapKeepsTheMessage(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	ac, err := jwt.DecodeAccountClaims(fk.token)
	if err != nil {
		t.Fatal(err)
	}
	// Under the cap by less than one revocation entry.
	ac.Description = strings.Repeat("d", (jwt.MaxTokenSize-len(fk.token))*3/4-30)
	if fk.token, err = ac.Encode(op); err != nil {
		t.Fatal(err)
	}
	if n := jwt.MaxTokenSize - len(fk.token); n > 60 {
		t.Fatalf("%d bytes under the cap", n)
	}
	_, err = RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)})
	const before, after = "revoke: refusing: the account record to push fails the local check: the account JWT does not decode with a valid signature: token size ", " exceeds maximum of 1048576 bytes: token too large (nothing was pushed)"
	if err == nil || !strings.HasPrefix(err.Error(), before) || !strings.HasSuffix(err.Error(), after) || fk.pushes != 0 {
		t.Fatalf("pushes %d, err = %v", fk.pushes, err)
	}
}
