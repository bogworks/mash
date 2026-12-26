package engine

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/store"
)

// fakeUserRevoker answers RevokeUsers with done (the account already revokes the key, tok is the record the servers agree
// on) or, when done is false, with a new signed record tok to push.
type fakeUserRevoker struct {
	calls    int
	users    []string
	senders  []string
	keysOnly []bool
	tok      string
	from     string // the record a new one is built from
	done     bool
	lose     string // the key the first read before a push says it would lose
	// signer, when set, makes each write build its record from from, not answer tok: the users revoked at the time given
	// and what is owed put back. made is the record it built.
	signer nkeys.KeyPair
	made   string
}

func (f *fakeUserRevoker) SignedFrom() string {
	if f.done {
		return f.tok
	}
	return f.from
}
func (f *fakeUserRevoker) AppliedNow(context.Context) (string, error) { return f.SignedFrom(), nil }
func (f *fakeUserRevoker) ReadBeforePush(context.Context, string) (string, string, error) {
	lose := f.lose
	f.lose = ""
	return f.SignedFrom(), lose, nil
}
func (f *fakeUserRevoker) LostRevocation(context.Context, string) (string, error) { return "", nil }
func (f *fakeUserRevoker) RevokeUsers(_ context.Context, sender string, users []string, at time.Time, keysOnly bool,
	owed policyapply.OwedRevocations) (string, bool, error) {
	f.calls++
	f.senders = append(f.senders, sender)
	f.users = append(f.users, users...)
	f.keysOnly = append(f.keysOnly, keysOnly)
	if f.signer != nil {
		ac, err := jwt.DecodeAccountClaims(f.from)
		if err != nil {
			return "", false, err
		}
		for _, u := range users {
			ac.RevokeAt(u, at)
		}
		owed.AddTo(ac)
		f.made, err = ac.Encode(f.signer)
		return f.made, false, err
	}
	return f.tok, f.done, nil
}

type reissueWorld struct {
	*createWorld
	rev *fakeUserRevoker
	rd  reissueDeps
}

func newReissueWorld(t *testing.T, endpoints []string, servers ...string) *reissueWorld {
	t.Helper()
	w := newCreateWorldWith(t, true, endpoints, servers...)
	kp, _ := nkeys.CreateAccount()
	w.keys.made = map[string]nkeys.KeyPair{"acme.dev.c": kp}
	rev := &fakeUserRevoker{tok: w.accountToken(t, 1), from: w.agreed}
	rw := &reissueWorld{createWorld: w, rev: rev}
	rw.rd = reissueDeps{Ledger: w.d.Ledger, Keys: w.keys, Revoker: rev, Cluster: w.cl, Owner: w.d.Owner, Account: w.d.Account,
		Trust: w.d.Trust, Limits: w.d.Limits, Servers: w.d.Servers, URLs: w.d.URLs, Issued: w.issued}
	return rw
}

func reissueOnce(user string) func(context.Context, func(context.Context) (nkeys.KeyPair, error), ReissueWriteFunc) error {
	return func(ctx context.Context, _ func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error {
		_, err := write(ctx, []string{user}, time.Unix(100, 0), func(context.Context) error { return nil })
		return err
	}
}

// reissueCounting is reissueOnce that counts the calls that record the new key.
func reissueCounting(user string, records *int) func(context.Context, func(context.Context) (nkeys.KeyPair, error), ReissueWriteFunc) error {
	return func(ctx context.Context, _ func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error {
		_, err := write(ctx, []string{user}, time.Unix(100, 0), func(context.Context) error { *records++; return nil })
		return err
	}
}

func TestReissueEndpointRefusals(t *testing.T) {
	ctx := context.Background()
	never := func(context.Context, func(context.Context) (nkeys.KeyPair, error), ReissueWriteFunc) error {
		t.Error("run was called")
		return nil
	}
	t.Run("generation moved", func(t *testing.T) {
		w := newReissueWorld(t, threeEndpoints, "s1", "s2")
		_, err := reissueEndpoint(ctx, w.rd, "acme.dev.c", w.rec.Generation+1, never)
		var mv *CreateMovedError
		if !errors.As(err, &mv) || mv.Now != w.rec.Generation {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("pending generation", func(t *testing.T) {
		w := newReissueWorld(t, threeEndpoints, "s1", "s2")
		if err := w.ledger.SetPending(listset.Record{Generation: w.rec.Generation + 1}); err != nil {
			t.Fatal(err)
		}
		_, err := reissueEndpoint(ctx, w.rd, "acme.dev.c", w.rec.Generation, never)
		var pe *CreatePendingError
		if !errors.As(err, &pe) || pe.Generation != w.rec.Generation+1 {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no policy file in the ledger", func(t *testing.T) {
		w := newCreateWorldWith(t, false, threeEndpoints, "s1", "s2")
		rd := reissueDeps{Ledger: w.d.Ledger, Keys: w.keys, Revoker: &fakeUserRevoker{}, Cluster: w.cl, Owner: "acme", Account: w.acct}
		_, err := reissueEndpoint(ctx, rd, "acme.dev.c", w.rec.Generation, never)
		if !errors.Is(err, policyapply.ErrNoReceivedInForce) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("not in the list set in force", func(t *testing.T) {
		w := newReissueWorld(t, []string{"acme.dev.a", "acme.ops.b"}, "s1", "s2")
		_, err := reissueEndpoint(ctx, w.rd, "acme.dev.c", w.rec.Generation, never)
		var np *NotUnderPolicyError
		if !errors.As(err, &np) || np.Sender != "acme.dev.c" || !strings.Contains(err.Error(), "endpoint acme.dev.c is not under the policy in force: it has no scoped key") {
			t.Fatalf("err = %v", err)
		}
		if w.ledger.locked {
			t.Error("the lock is still held")
		}
	})
	t.Run("no scoped key", func(t *testing.T) {
		w := newReissueWorld(t, threeEndpoints, "s1", "s2")
		w.keys.made = nil
		_, err := reissueEndpoint(ctx, w.rd, "acme.dev.c", w.rec.Generation, never)
		var np *NotUnderPolicyError
		if !errors.As(err, &np) || np.Sender != "acme.dev.c" {
			t.Fatalf("err = %v", err)
		}
		if w.keys.made != nil {
			t.Error("a key was made")
		}
	})
	t.Run("another owner", func(t *testing.T) {
		w := newReissueWorld(t, threeEndpoints, "s1", "s2")
		if _, err := reissueEndpoint(ctx, w.rd, "other.dev.c", w.rec.Generation, never); err == nil {
			t.Fatal("no error")
		}
	})
}

func TestReissueEndpointWritesAndReplacesUnderTheLock(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	calls, wrote := 0, 0
	var inRun ReissueWritten
	res, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, scoped func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error {
		calls++
		if !w.ledger.locked {
			t.Error("run without the ledger lock")
		}
		a, err := scoped(ctx)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := scoped(ctx)
		a.Wipe() // wiping one pair leaves the next one usable
		if _, err := b.PublicKey(); err != nil {
			t.Errorf("a second pair was wiped with the first: %v", err)
		}
		r, err := write(ctx, []string{"UUSER"}, time.Unix(100, 0), func(context.Context) error { return nil })
		wrote++
		inRun = r
		if !w.ledger.locked {
			t.Error("the lock was released after write")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || wrote != 1 || w.cl.pushes != 1 || w.rev.calls != 1 || w.rev.users[0] != "UUSER" || w.rev.senders[0] != "acme.dev.c" {
		t.Errorf("calls %d, writes %d, pushes %d, revokes %d %v", calls, wrote, w.cl.pushes, w.rev.calls, w.rev.users)
	}
	if both := []string{"s1", "s2"}; !reflect.DeepEqual(inRun, ReissueWritten{Proved: 2, Servers: 2, ByApplied: both}) ||
		!reflect.DeepEqual(res, ReissueEndpointResult{Proved: 2, Servers: 2, ByApplied: both, Generation: int(w.rec.Generation)}) {
		t.Errorf("result %+v (in run %+v)", res, inRun)
	}
	if w.ledger.locked {
		t.Error("the lock is still held")
	}
	if w.ledger.replaced != 1 {
		t.Fatalf("%d replacements", w.ledger.replaced)
	}
	rec, err := w.ledger.InForce()
	if err != nil {
		t.Fatal(err)
	}
	if rec != w.rec {
		t.Errorf("record %+v, was %+v", rec, w.rec)
	}
	ls, ok, _ := w.ledger.InForceListSet()
	if !ok || listset.DigestListSet(ls) != w.rec.Content || ls.Base != w.ls.Base {
		t.Errorf("the list set changed (ok %v)", ok)
	}
	if jwt, _ := w.ledger.InForceJWT(); jwt != w.rev.tok {
		t.Errorf("JWT %q, want the pushed record", jwt)
	}
	if got, _ := w.ledger.InForceReceived(); string(got) != string(w.rcv) {
		t.Error("the file in force changed")
	}
}

// A rerun whose record in force already is the agreed record pushes and replaces nothing.
func TestReissueEndpointRerunWithTheLedgerCurrentDoesNotReplace(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	w.rev.done = true
	w.cl = newFakeCluster(w.rev.tok, "s1", "s2") // the servers agree on the record that already revokes the key
	w.rd.Cluster = w.cl
	unlock, _ := w.ledger.Lock(context.Background())
	err := w.ledger.ReplaceInForce(context.Background(), w.rec.Generation, w.rec, policyapply.InForceDetail{JWT: w.rev.tok, ListSet: &w.ls, Received: w.rcv})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	w.ledger.replaced = 0
	res, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, reissueOnce("UUSER"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Done || res.Proved != 2 || w.cl.pushes != 0 || w.ledger.replaced != 0 {
		t.Errorf("%+v, pushes %d, replaced %d", res, w.cl.pushes, w.ledger.replaced)
	}
}

// A rerun after a run that was stopped before it replaced the record in force repairs the ledger: it pushes nothing and
// stores the agreed record as the JWT in force, as a delete does.
func TestReissueEndpointRerunRepairsAStaleLedger(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	w.rev.done = true
	w.cl = newFakeCluster(w.rev.tok, "s1", "s2")
	w.rd.Cluster = w.cl
	res, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, reissueOnce("UUSER"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Done || w.cl.pushes != 0 || w.ledger.replaced != 1 {
		t.Errorf("%+v, pushes %d, replaced %d", res, w.cl.pushes, w.ledger.replaced)
	}
	if jwt, _ := w.ledger.InForceJWT(); jwt != w.rev.tok {
		t.Errorf("JWT %q, want the agreed record", jwt)
	}
	if rec, _ := w.ledger.InForce(); rec != w.rec {
		t.Errorf("record %+v, was %+v", rec, w.rec)
	}
}

// A failure of the ledger update after a proved push is a *LedgerUpdateError, which the caller tells from a failure
// before the push.
func TestReissueEndpointLedgerFailureAfterTheProofIsTyped(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	boom := errors.New("kv down")
	w.ledger.replaceErr = boom
	_, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, reissueOnce("UUSER"))
	var le *LedgerUpdateError
	if !errors.As(err, &le) || !errors.Is(err, boom) || w.cl.pushes != 1 {
		t.Fatalf("err = %v, pushes %d", err, w.cl.pushes)
	}
	var pu *PushError
	if errors.As(err, &pu) {
		t.Error("a ledger failure is not a push error")
	}
	// the size error from the ledger after the push is a ledger failure too, never a refusal before it
	w2 := newReissueWorld(t, threeEndpoints, "s1", "s2")
	w2.ledger.replaceErr = policyapply.ErrValueTooLarge
	_, err = reissueEndpoint(context.Background(), w2.rd, "acme.dev.c", w2.rec.Generation, reissueOnce("UUSER"))
	if !errors.As(err, &le) || !errors.Is(err, policyapply.ErrValueTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

// A failure while pushing is a *PushError; a refusal from the issuer before the push is returned as it is.
func TestReissueEndpointErrorsBeforeAndAfterThePush(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	w.cl.pushErr = errors.New("connection reset")
	_, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, reissueOnce("UUSER"))
	var pu *PushError
	if !errors.As(err, &pu) {
		t.Fatalf("a push failure: %v", err)
	}
	w = newReissueWorld(t, threeEndpoints, "s1", "s2")
	w.rd.Revoker = &refusingRevoker{}
	_, err = reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, reissueOnce("UUSER"))
	if err == nil || errors.As(err, &pu) || w.cl.pushes != 0 {
		t.Fatalf("a refusal before the push: %v, pushes %d", err, w.cl.pushes)
	}
}

type refusingRevoker struct{ fakeUserRevoker }

func (*refusingRevoker) RevokeUsers(context.Context, string, []string, time.Time, bool, policyapply.OwedRevocations) (string, bool, error) {
	return "", false, errors.New("the servers hold different records")
}

func TestReissueEndpointWriteErrorLeavesTheLedger(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	w.rd.Limits = []listset.ServerLimits{{Server: "s1", MaxAccountJWT: 10}}
	res, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, reissueOnce("UUSER"))
	var se *CreateSizeError
	if !errors.As(err, &se) || se.Limit != 10 {
		t.Fatalf("err = %v", err)
	}
	if !reflect.DeepEqual(res, ReissueEndpointResult{}) || w.cl.pushes != 0 || w.ledger.replaced != 0 || w.ledger.locked {
		t.Errorf("result %+v, pushes %d, replacements %d, locked %v", res, w.cl.pushes, w.ledger.replaced, w.ledger.locked)
	}
	if jwt, _ := w.ledger.InForceJWT(); jwt != w.agreed {
		t.Errorf("JWT %q", jwt)
	}
}

func TestReissueEndpointPartialWritePassesThrough(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2", "s3")
	w.cl = newFakeCluster(w.rev.tok, "s1", "s2", "s3")
	w.cl.notLoaded["s3"] = true
	w.cl.stored["s3"] = "old-record"
	w.rev.done = true
	w.rd.Cluster = w.cl
	w.rd.URLs = map[string]string{"s1": "tls://s1:4222", "s3": "tls://s3:4222"}
	res, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, reissueOnce("UUSER"))
	var pe *policyapply.PartialWriteError
	if !errors.As(err, &pe) || pe.NotTook["s3"] == "" {
		t.Fatalf("err = %v, %+v", err, pe)
	}
	if pe.URLs["s1"] != "tls://s1:4222" {
		t.Errorf("URLs = %v", pe.URLs)
	}
	if !reflect.DeepEqual(res, ReissueEndpointResult{}) || w.ledger.replaced != 0 {
		t.Errorf("result %+v, replaced %d", res, w.ledger.replaced)
	}
}

func TestReissueEndpointRunError(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	boom := errors.New("boom")
	res, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, func(context.Context, func(context.Context) (nkeys.KeyPair, error), ReissueWriteFunc) error {
		return boom
	})
	if err != boom || !reflect.DeepEqual(res, ReissueEndpointResult{}) {
		t.Fatalf("err %v, result %+v", err, res)
	}
	if w.rev.calls != 0 || w.cl.pushes != 0 || w.ledger.replaced != 0 || w.ledger.locked {
		t.Errorf("revokes %d, pushes %d, replacements %d, locked %v", w.rev.calls, w.cl.pushes, w.ledger.replaced, w.ledger.locked)
	}
}

// A reissue makes the record it writes the new baseline, so it refuses, as a create and a delete do, a record that lost
// an endpoint's scoped key, on a rerun too.
func TestReissueEndpointRefusesARecordThatLostWhatMashPutThere(t *testing.T) {
	const target = "acme.dev.c"
	for _, tc := range []struct {
		name string
		held []string // the endpoints whose scoped keys the servers' record has
		done bool     // a rerun: that record already revokes the old key
		want string   // "" when the reissue goes on
	}{
		{"nothing lost", threeEndpoints, false, ""},
		{"nothing lost, on a rerun", threeEndpoints, true, ""},
		{"another endpoint's key", []string{"acme.dev.a", target}, false, "acme.ops.b: its scoped key is missing"},
		{"another endpoint's key, on a rerun", []string{"acme.dev.a", target}, true, "acme.ops.b: its scoped key is missing"},
		{"the target's key", []string{"acme.dev.a", "acme.ops.b"}, false, "acme.dev.c: its scoped key is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newReissueWorld(t, threeEndpoints, "s1", "s2")
			w.commit(w.keyedToken(t, threeEndpoints...))
			w.rd.Ledger = w.ledger
			have := w.keyedToken(t, tc.held...)
			w.cl = newFakeCluster(have, "s1", "s2")
			w.rd.Cluster = w.cl
			w.rev.from, w.rev.done = have, tc.done
			if tc.done {
				w.rev.tok = have
			}
			records := 0
			_, err := reissueEndpoint(context.Background(), w.rd, target, w.rec.Generation, reissueCounting("UUSER", &records))
			if tc.want != "" && records != 0 {
				t.Errorf("the key was recorded %d times before a refusal", records)
			}
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var re *CreateRecordError
			if !errors.As(err, &re) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v", err)
			}
			if w.cl.pushes != 0 || w.ledger.replaced != 0 {
				t.Errorf("pushes %d, replacements %d", w.cl.pushes, w.ledger.replaced)
			}
		})
	}
}

// A record step that fails stops the write with nothing pushed (#2877).
func TestReissueRecordFailurePushesNothing(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	stop := errors.New("not recorded")
	_, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation,
		func(ctx context.Context, _ func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error {
			_, err := write(ctx, []string{"UUSER"}, time.Unix(100, 0), func(context.Context) error { return stop })
			return err
		})
	var pe *PushError
	if !errors.Is(err, stop) || errors.As(err, &pe) {
		t.Fatalf("err = %v, want the record's, with nothing pushed", err)
	}
	if w.cl.pushes != 0 || w.ledger.replaced != 0 {
		t.Errorf("pushes %d, replacements %d", w.cl.pushes, w.ledger.replaced)
	}
}

// losableLedger refuses CheckLease once lost is set.
type losableLedger struct {
	*lockLedger
	lost *bool
}

func (l losableLedger) CheckLease(context.Context) error {
	if *l.lost {
		return policyapply.ErrLeaseLost
	}
	return nil
}

// A lease lost while the record was written stops the write with nothing pushed.
func TestReissueLeaseLostDuringTheRecordPushesNothing(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	lost := false
	w.rd.Ledger = losableLedger{w.ledger, &lost}
	_, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation,
		func(ctx context.Context, _ func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error {
			_, err := write(ctx, []string{"UUSER"}, time.Unix(100, 0), func(context.Context) error { lost = true; return nil })
			return err
		})
	if !errors.Is(err, policyapply.ErrLeaseLost) || w.cl.pushes != 0 || w.ledger.replaced != 0 {
		t.Fatalf("err = %v, pushes %d, replacements %d", err, w.cl.pushes, w.ledger.replaced)
	}
}

// A write tried again after a revocation it would have lost asks for the record again and then pushes once.
func TestReissueRecordsAgainWhenTheWriteIsTriedAgain(t *testing.T) {
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	w.rev.lose = "ULOST"
	records := 0
	_, err := reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation,
		func(ctx context.Context, _ func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error {
			_, err := write(ctx, []string{"UUSER"}, time.Unix(100, 0), func(context.Context) error { records++; return nil })
			return err
		})
	if err != nil || records != 2 || w.cl.pushes != 1 || w.ledger.replaced != 1 {
		t.Fatalf("err = %v, records %d, pushes %d, replacements %d", err, records, w.cl.pushes, w.ledger.replaced)
	}
}

// The write revokes earlier keys whose revocation the servers lost, and puts back any other lost one at its date: none
// refuses it, and none is dated earlier than the record in force dates it (#2880, #3029).
func TestReissueWriteAcceptsTheLossItRepairs(t *testing.T) {
	const target = "acme.dev.c"
	key := func() string { u, _ := nkeys.CreateUser(); p, _ := u.PublicKey(); return p }
	const marked = "1970-01-01T00:01:40Z"
	mine, other, current := key(), key(), key()
	pq, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44) // a revocation list names it by its ID
	if err != nil {
		t.Fatal(err)
	}
	long, err := pq.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		lost  string
		by    string // when the issue record says it was revoked
		users []string
		at    time.Time
		want  int64 // the date of the lost key's revocation in the record written
		back  int   // the revocations put back
	}{
		{"the lost key", mine, marked, []string{current, mine}, time.Unix(200, 0), 200, 0},
		{"another lost key", mine, marked, []string{current, other}, time.Unix(200, 0), 100, 1},
		{"dated after the write", mine, marked, []string{current, mine}, time.Unix(50, 0), 100, 0},
		{"the lost post-quantum key", long, marked, []string{current, long}, time.Unix(200, 0), 200, 0},
		{"another lost post-quantum key", long, marked, []string{current, other}, time.Unix(200, 0), 100, 1},
		{"post-quantum, dated after the write", long, marked, []string{current, long}, time.Unix(50, 0), 100, 0},
		{"dated after the write, not marked in the issue record", long, "", []string{current, long}, time.Unix(50, 0), 100, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newReissueWorld(t, threeEndpoints, "s1", "s2")
			have := w.keyedToken(t, threeEndpoints...)
			ac, err := jwt.DecodeAccountClaims(have)
			if err != nil {
				t.Fatal(err)
			}
			ac.RevokeAt(tc.lost, time.Unix(100, 0))
			committed, err := ac.Encode(w.op)
			if err != nil {
				t.Fatal(err)
			}
			w.commit(committed)
			w.issued.recs = []store.Issued{{PublicKey: tc.lost, RevokedAt: tc.by}}
			w.rd.Ledger = w.ledger
			w.cl = newFakeCluster(have, "s1", "s2")
			w.rd.Cluster = w.cl
			w.rev.from, w.rev.signer = have, w.op
			var wrote ReissueWritten
			res, err := reissueEndpoint(context.Background(), w.rd, target, w.rec.Generation,
				func(ctx context.Context, _ func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) (err error) {
					wrote, err = write(ctx, tc.users, tc.at, func(context.Context) error { return nil })
					return err
				})
			if err != nil || w.cl.pushes != 1 || w.ledger.replaced != 1 {
				t.Fatalf("err %v, pushes %d, replacements %d", err, w.cl.pushes, w.ledger.replaced)
			}
			if res.PutBack != tc.back || wrote.PutBack != tc.back {
				t.Errorf("put back %d and %d, want %d", res.PutBack, wrote.PutBack, tc.back)
			}
			inForce, err := w.ledger.InForceJWT()
			if err != nil {
				t.Fatal(err)
			}
			for where, tok := range map[string]string{"the servers": w.cl.applied["s1"], "the ledger": inForce} {
				got, err := jwt.DecodeAccountClaims(tok)
				if err != nil {
					t.Fatal(err)
				}
				for _, u := range tc.users {
					want := tc.at.Unix()
					if u == tc.lost {
						want = tc.want
					}
					if at := got.Revocations[apply.RevocationKey(u)]; at != want {
						t.Errorf("%s revoke %.8s at %d, want %d", where, u, at, want)
					}
				}
				if at := got.Revocations[apply.RevocationKey(tc.lost)]; at != tc.want {
					t.Errorf("%s revoke the lost key at %d, want %d", where, at, tc.want)
				}
			}
		})
	}
}

// Earlier keys are cancelled by themselves under the caller's policy lock, in one push, and the record written becomes
// the one in force. The endpoint need not exist any more.
func TestCancelKeys(t *testing.T) {
	ctx := context.Background()
	at := time.Unix(200, 0)
	world := func(t *testing.T) *reissueWorld {
		w := newReissueWorld(t, []string{"acme.dev.a", "acme.ops.b"}, "s1", "s2")
		w.commit(w.keyedToken(t, "acme.dev.a", "acme.ops.b"))
		w.rd.Ledger = w.ledger
		have, err := w.ledger.InForceJWT()
		if err != nil {
			t.Fatal(err)
		}
		w.cl = newFakeCluster(have, "s1", "s2")
		w.rd.Cluster = w.cl
		w.rev.from = have
		return w
	}
	unchanged := func(t *testing.T, w *reissueWorld) {
		t.Helper()
		if w.rev.calls != 0 || w.cl.pushes != 0 || w.ledger.replaced != 0 {
			t.Errorf("revokes %d, pushes %d, replacements %d", w.rev.calls, w.cl.pushes, w.ledger.replaced)
		}
	}
	t.Run("without the lock", func(t *testing.T) {
		w := world(t)
		if _, err := cancelKeys(ctx, w.rd, "acme.dev.gone", w.rec.Generation, []string{"U1"}, at, func(context.Context) error { return nil }); err == nil {
			t.Error("cancelled without the policy lock")
		}
		unchanged(t, w)
	})
	t.Run("generation moved", func(t *testing.T) {
		w := world(t)
		unlock, err := w.ledger.Lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		var mv *CreateMovedError
		if _, err := cancelKeys(ctx, w.rd, "acme.dev.gone", w.rec.Generation+1, []string{"U1"}, at, func(context.Context) error { return nil }); !errors.As(err, &mv) {
			t.Errorf("err = %v", err)
		}
		unchanged(t, w)
	})
	t.Run("pending generation", func(t *testing.T) {
		w := world(t)
		if err := w.ledger.SetPending(listset.Record{Generation: w.rec.Generation + 1}); err != nil {
			t.Fatal(err)
		}
		unlock, err := w.ledger.Lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		var pe *CreatePendingError
		if _, err := cancelKeys(ctx, w.rd, "acme.dev.gone", w.rec.Generation, []string{"U1"}, at, func(context.Context) error { return nil }); !errors.As(err, &pe) {
			t.Errorf("err = %v", err)
		}
		unchanged(t, w)
	})
	t.Run("two keys of a deleted endpoint", func(t *testing.T) {
		w := world(t)
		unlock, err := w.ledger.Lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		got, err := cancelKeys(ctx, w.rd, "acme.dev.gone", w.rec.Generation, []string{"U1", "U2"}, at, func(context.Context) error { return nil })
		if err != nil || got.Proved != 2 || got.Servers != 2 || got.Done || !slices.Equal(got.ByApplied, []string{"s1", "s2"}) {
			t.Fatalf("%+v, %v", got, err)
		}
		if !slices.Equal(w.rev.users, []string{"U1", "U2"}) || !slices.Equal(w.rev.keysOnly, []bool{true}) || w.cl.pushes != 1 || w.ledger.replaced != 1 {
			t.Errorf("users %v, keysOnly %v, pushes %d, replacements %d", w.rev.users, w.rev.keysOnly, w.cl.pushes, w.ledger.replaced)
		}
		if tok, err := w.ledger.InForceJWT(); err != nil || tok != w.rev.tok {
			t.Errorf("the record in force is not the one written: %v", err)
		}
	})
}

// A damaged entry of the issue record does not stop the cancellation of another key (ADR 0269), and a committed
// revocation of the damaged entry's key that the servers lost is put back like any other. A reissue stops on any damaged
// entry.
func TestCancelKeysWithADamagedIssueRecord(t *testing.T) {
	ctx := context.Background()
	key := func() string { u, _ := nkeys.CreateUser(); p, _ := u.PublicKey(); return p }
	lost, bad := key(), key()
	for _, tc := range []struct {
		name    string
		badLost bool // the servers lost the revocation of the damaged entry's key too
		reissue bool
		want    bool
	}{
		{name: "another key's entry", want: true},
		{name: "its revocation is lost", badLost: true, want: true},
		{name: "a reissue", reissue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newReissueWorld(t, threeEndpoints, "s1", "s2")
			ac, err := jwt.DecodeAccountClaims(w.keyedToken(t, threeEndpoints...))
			if err != nil {
				t.Fatal(err)
			}
			ac.RevokeAt(bad, time.Unix(100, 0))
			have := ""
			if !tc.badLost {
				if have, err = ac.Encode(w.op); err != nil {
					t.Fatal(err)
				}
			}
			ac.RevokeAt(lost, time.Unix(100, 0))
			committed, err := ac.Encode(w.op)
			if err != nil {
				t.Fatal(err)
			}
			if tc.badLost {
				delete(ac.Revocations, bad)
				delete(ac.Revocations, lost)
				if have, err = ac.Encode(w.op); err != nil {
					t.Fatal(err)
				}
			}
			w.commit(committed)
			w.rd.Ledger = w.ledger
			w.cl = newFakeCluster(have, "s1", "s2")
			w.rd.Cluster = w.cl
			w.rev.from, w.rev.signer = have, w.op
			w.issued.recs = []store.Issued{{PublicKey: lost, RevokedAt: "2026-01-01T00:00:00Z"}}
			w.issued.damaged = []error{&admin.DamagedEntryError{Key: bad, Reason: "unreadable entry"}}
			at := time.Unix(200, 0)
			if tc.reissue {
				_, err = reissueEndpoint(ctx, w.rd, "acme.dev.c", w.rec.Generation, reissueOnce(lost))
			} else {
				unlock, lerr := w.ledger.Lock(ctx)
				if lerr != nil {
					t.Fatal(lerr)
				}
				defer unlock()
				_, err = cancelKeys(ctx, w.rd, "acme.dev.gone", w.rec.Generation, []string{lost}, at, func(context.Context) error { return nil })
			}
			if tc.want {
				if err != nil || w.cl.pushes != 1 || w.ledger.replaced != 1 {
					t.Fatalf("err %v, pushes %d, replacements %d", err, w.cl.pushes, w.ledger.replaced)
				}
				got, err := jwt.DecodeAccountClaims(w.cl.applied["s1"])
				if err != nil {
					t.Fatal(err)
				}
				if at := got.Revocations[bad]; at != 100 {
					t.Errorf("the damaged entry's key is revoked at %d, want 100", at)
				}
				return
			}
			var re *CreateRecordError
			if err == nil || errors.As(err, &re) != tc.badLost || w.cl.pushes != 0 || w.ledger.replaced != 0 {
				t.Fatalf("err %v, pushes %d, replacements %d", err, w.cl.pushes, w.ledger.replaced)
			}
			if tc.badLost && (len(re.Differs) != 1 || !strings.Contains(re.Differs[0], bad[:8])) {
				t.Errorf("differs %q, want the damaged entry's key", re.Differs)
			}
		})
	}
}

// A cancellation that reached every server but not the ledger leaves the servers one revocation ahead of the record in
// force. The next change accepts that and records it (ADR 0234).
func TestChangeAfterACancellationTheLedgerMissed(t *testing.T) {
	ctx := context.Background()
	w := newReissueWorld(t, threeEndpoints, "s1", "s2")
	committed := w.keyedToken(t, threeEndpoints...)
	w.commit(committed)
	w.rd.Ledger = w.ledger
	u, _ := nkeys.CreateUser()
	lost, _ := u.PublicKey()
	w.cl = newFakeCluster(committed, "s1", "s2")
	w.rd.Cluster = w.cl
	w.rev.from, w.rev.signer = committed, w.op
	w.ledger.replaceErr = errors.New("no answer")
	unlock, err := w.ledger.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var le *LedgerUpdateError
	_, err = cancelKeys(ctx, w.rd, "acme.dev.gone", w.rec.Generation, []string{lost}, time.Unix(200, 0), func(context.Context) error { return nil })
	unlock()
	if !errors.As(err, &le) || w.cl.pushes != 1 {
		t.Fatalf("err %v, pushes %d", err, w.cl.pushes)
	}
	have := w.rev.made
	if ok, why := policyapply.HoldsCommitted(have, committed, nil); !ok {
		t.Errorf("the servers' record does not count as the one in force: %s", why)
	}
	w.ledger.replaceErr = nil
	cur, _ := nkeys.CreateUser()
	old, _ := cur.PublicKey()
	w.rev.from = have
	if _, err := reissueEndpoint(ctx, w.rd, "acme.dev.c", w.rec.Generation, reissueOnce(old)); err != nil {
		t.Fatalf("the next change: %v", err)
	}
	tok, err := w.ledger.InForceJWT()
	if err != nil || tok != w.rev.made {
		t.Fatalf("the record in force is not the one written: %v", err)
	}
	got, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revocations[lost] != 200 || got.Revocations[old] != 100 {
		t.Errorf("revocations %v, want %.8s at 200 and %.8s at 100", got.Revocations, lost, old)
	}
}
