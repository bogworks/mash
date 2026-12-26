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

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/store"
)

// fakeRemover answers RemoveEndpoint with done (the account already lacks the key, tok is the record the servers agree
// on) or, when done is false, with a new signed record tok to push.
type fakeRemover struct {
	calls int
	users []string
	tok   string
	from  string // the record a new one is built from
	done  bool
	// signer, when set, makes each write build its record from from: the keys committed gone, user revoked at the time
	// given, and what is owed put back. made is the record it built.
	signer nkeys.KeyPair
	made   string
}

func (f *fakeRemover) SignedFrom() string {
	if f.done {
		return f.tok
	}
	return f.from
}
func (f *fakeRemover) AppliedNow(context.Context) (string, error) { return f.SignedFrom(), nil }
func (f *fakeRemover) ReadBeforePush(context.Context, string) (string, string, error) {
	return f.SignedFrom(), "", nil
}
func (f *fakeRemover) LostRevocation(context.Context, string) (string, error) { return "", nil }
func (f *fakeRemover) RemoveEndpoint(_ context.Context, _, user string, at time.Time, committed []string, _ bool, _ []string,
	owed policyapply.OwedRevocations) (string, bool, error) {
	f.calls++
	f.users = append(f.users, user)
	if f.signer != nil {
		ac, err := jwt.DecodeAccountClaims(f.from)
		if err != nil {
			return "", false, err
		}
		for _, k := range committed {
			delete(ac.SigningKeys, k)
		}
		ac.RevokeAt(user, at)
		owed.AddTo(ac)
		f.made, err = ac.Encode(f.signer)
		return f.made, false, err
	}
	return f.tok, f.done, nil
}

// deleteWorld is a createWorld with the endpoints of the list set in force, a remover and the deleteDeps over them.
type deleteWorld struct {
	*createWorld
	rem *fakeRemover
	dd  deleteDeps
}

func newDeleteWorld(t *testing.T, endpoints []string, servers ...string) *deleteWorld {
	t.Helper()
	w := newCreateWorldWith(t, true, endpoints, servers...)
	for _, e := range endpoints { // an endpoint in force has its scoped key in the key store
		if _, err := w.keys.EndpointKey(e, true); err != nil {
			t.Fatal(err)
		}
	}
	rem := &fakeRemover{tok: w.agreed, from: w.agreed}
	dw := &deleteWorld{createWorld: w, rem: rem}
	dw.dd = deleteDeps{Ledger: w.d.Ledger, Keys: w.keys, Issued: w.issued, Remover: rem, Cluster: w.cl, Owner: w.d.Owner, Account: w.d.Account,
		Trust: w.d.Trust, Limits: w.d.Limits, Servers: w.d.Servers, URLs: w.d.URLs}
	return dw
}

// deleteHeld is deleteEndpoint as a delete calls it: with the ledger lock already held.
func deleteHeld(ctx context.Context, d deleteDeps, sender string, gen uint64, run func(context.Context, DeleteWriteFunc) error) (DeleteEndpointResult, error) {
	unlock, err := d.Ledger.Lock(ctx)
	if err != nil {
		return DeleteEndpointResult{}, err
	}
	defer unlock()
	return deleteEndpoint(ctx, d, sender, gen, run)
}

// unheldLedger is a ledger that, as KVLedger does, refuses CheckLease while its lock is not held.
type unheldLedger struct{ *lockLedger }

func (l unheldLedger) CheckLease(context.Context) error {
	if !l.locked {
		return policyapply.ErrLeaseLost
	}
	return nil
}

// A delete takes the ledger lock once, by its caller: deleteEndpoint takes it no second time, and refuses without it.
func TestDeleteEndpointRunsUnderTheCallersLock(t *testing.T) {
	ctx := context.Background()
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	w.dd.Ledger = unheldLedger{w.ledger}
	write := func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
		return err
	}
	if _, err := deleteEndpoint(ctx, w.dd, "acme.dev.c", w.rec.Generation, write); !errors.Is(err, policyapply.ErrLeaseLost) || w.cl.pushes != 0 {
		t.Fatalf("without the lock: err %v, pushes %d", err, w.cl.pushes)
	}
	if _, err := deleteHeld(ctx, w.dd, "acme.dev.c", w.rec.Generation, write); err != nil {
		t.Fatal(err)
	}
	if w.ledger.locks != 1 {
		t.Errorf("the ledger lock was taken %d times", w.ledger.locks)
	}
}

var threeEndpoints = []string{"acme.dev.a", "acme.dev.c", "acme.ops.b"}

func TestDeleteEndpointRefusals(t *testing.T) {
	ctx := context.Background()
	never := func(context.Context, DeleteWriteFunc) error { t.Error("run was called"); return nil }
	t.Run("generation moved", func(t *testing.T) {
		w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
		_, err := deleteHeld(ctx, w.dd, "acme.dev.c", w.rec.Generation+1, never)
		var mv *CreateMovedError
		if !errors.As(err, &mv) || mv.Now != w.rec.Generation {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("pending generation", func(t *testing.T) {
		w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
		if err := w.ledger.SetPending(listset.Record{Generation: w.rec.Generation + 1}); err != nil {
			t.Fatal(err)
		}
		_, err := deleteHeld(ctx, w.dd, "acme.dev.c", w.rec.Generation, never)
		var pe *CreatePendingError
		if !errors.As(err, &pe) || pe.Generation != w.rec.Generation+1 {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no policy file in the ledger", func(t *testing.T) {
		w := newCreateWorldWith(t, false, threeEndpoints, "s1", "s2")
		dw := &deleteWorld{createWorld: w, rem: &fakeRemover{}}
		dw.dd = deleteDeps{Ledger: w.d.Ledger, Keys: w.keys, Remover: dw.rem, Cluster: w.cl, Owner: "acme", Account: w.acct}
		_, err := deleteHeld(ctx, dw.dd, "acme.dev.c", w.rec.Generation, never)
		if !errors.Is(err, policyapply.ErrNoReceivedInForce) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("another owner", func(t *testing.T) {
		w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
		if _, err := deleteHeld(ctx, w.dd, "other.dev.c", w.rec.Generation, never); err == nil {
			t.Fatal("no error")
		}
	})
}

func TestDeleteEndpointWritesAndReplacesUnderTheLock(t *testing.T) {
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	w.rem.tok = w.accountToken(t, 1) // a record unlike the agreed one, so a stale one left in the ledger shows
	calls, wrote := 0, 0
	var inRun DeleteEndpointResult
	res, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		calls++
		if !w.ledger.locked {
			t.Error("run without the ledger lock")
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
	if calls != 1 || wrote != 1 || w.cl.pushes != 1 || w.rem.calls != 1 || w.rem.users[0] != "UUSER" {
		t.Errorf("calls %d, writes %d, pushes %d, removes %d %v", calls, wrote, w.cl.pushes, w.rem.calls, w.rem.users)
	}
	if !reflect.DeepEqual(res, inRun) || !slices.Equal(res.ByApplied, []string{"s1", "s2"}) || res.Done || res.Generation != int(w.rec.Generation) || res.Proved != 2 || res.Servers != 2 {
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
	if rec.Generation != w.rec.Generation || rec.Received != w.rec.Received {
		t.Errorf("record %+v, was %+v", rec, w.rec)
	}
	if rec.Content == w.rec.Content || rec.Signed == w.rec.Signed {
		t.Error("the digests did not change")
	}
	ls, ok, _ := w.ledger.InForceListSet()
	c, err := listset.Compile(ls)
	if !ok || err != nil || ls.Base != w.ls.Base || rec.Content != listset.DigestListSet(ls) || rec.Signed != listset.DigestCompiled(c) {
		t.Fatalf("list set: ok %v, err %v, base %d", ok, err, ls.Base)
	}
	var senders []string
	for _, e := range c.Endpoints {
		senders = append(senders, e.Sender)
	}
	if !slices.Equal(senders, []string{"acme.dev.a", "acme.ops.b"}) {
		t.Errorf("endpoints in force: %v", senders)
	}
	if jwt, _ := w.ledger.InForceJWT(); jwt != w.rem.tok {
		t.Errorf("JWT %q, want the pushed record", jwt)
	}
	if got, _ := w.ledger.InForceReceived(); string(got) != string(w.rcv) {
		t.Error("the file in force changed")
	}
}

func TestDeleteEndpointPartialWriteLeavesTheLedger(t *testing.T) {
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2", "s3")
	w.rem.done = true // the account lacks the key: every server is proved, not pushed to
	w.cl = newFakeCluster(w.rem.tok, "s1", "s2", "s3")
	w.cl.notLoaded["s3"] = true
	w.cl.stored["s3"] = "old-record"
	w.dd.Cluster = w.cl
	w.dd.URLs = map[string]string{"s1": "tls://s1:4222", "s3": "tls://s3:4222"}
	res, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
		return err
	})
	var pe *policyapply.PartialWriteError
	if !errors.As(err, &pe) || !slices.Equal(pe.Took, []string{"s1", "s2"}) || pe.NotTook["s3"] == "" {
		t.Fatalf("err = %v, %+v", err, pe)
	}
	if pe.URLs["s1"] != "tls://s1:4222" {
		t.Errorf("URLs = %v", pe.URLs)
	}
	if !reflect.DeepEqual(res, DeleteEndpointResult{}) {
		t.Errorf("result %+v", res)
	}
	if w.ledger.replaced != 0 {
		t.Error("the record in force was replaced")
	}
	// Once the third server stores the record too, a rerun is proved on all three.
	w.cl.stored["s3"] = w.rem.tok
	res, err = deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
		return err
	})
	if err != nil || res.Proved != 3 || !res.Done || w.ledger.replaced != 1 {
		t.Fatalf("err %v, %+v, replaced %d", err, res, w.ledger.replaced)
	}
}

// Case (b): the key is gone from the account but the ledger still has the endpoint: nothing is pushed, the servers are
// proved again and the ledger is replaced.
func TestDeleteEndpointRerunKeyGoneLedgerStillHasIt(t *testing.T) {
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	w.rem.done = true
	res, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Done || res.Proved != 2 || w.cl.pushes != 0 || w.ledger.replaced != 1 {
		t.Errorf("%+v, pushes %d, replaced %d", res, w.cl.pushes, w.ledger.replaced)
	}
	if jwt, _ := w.ledger.InForceJWT(); jwt != w.rem.tok {
		t.Errorf("JWT %q, want the agreed record", jwt)
	}
	ls, _, _ := w.ledger.InForceListSet()
	if c, _ := listset.Compile(ls); len(c.Endpoints) != 2 {
		t.Errorf("%d endpoints in force", len(c.Endpoints))
	}
}

// Case (c): the endpoint is already out of the list set in force: the ledger is not touched.
func TestDeleteEndpointRerunAlreadyAbsentFromTheRecord(t *testing.T) {
	w := newDeleteWorld(t, []string{"acme.dev.a", "acme.ops.b"}, "s1", "s2")
	w.rem.done = true
	before, _ := w.ledger.InForce()
	kept, _ := w.ledger.InForceJWT()
	res, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Done || w.cl.pushes != 0 || w.ledger.replaced != 0 {
		t.Errorf("%+v, pushes %d, replaced %d", res, w.cl.pushes, w.ledger.replaced)
	}
	if after, _ := w.ledger.InForce(); after != before {
		t.Error("the record changed")
	}
	if jwt, _ := w.ledger.InForceJWT(); jwt != kept {
		t.Errorf("JWT %q, want the one in force kept", jwt)
	}
}

func TestDeleteEndpointSizeRefusalBeforeAnyPush(t *testing.T) {
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	w.dd.Limits = []listset.ServerLimits{{Server: "s1", MaxAccountJWT: 10}}
	_, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
		return err
	})
	var se *CreateSizeError
	if !errors.As(err, &se) || se.Limit != 10 {
		t.Fatalf("err = %v", err)
	}
	if w.cl.pushes != 0 || w.ledger.replaced != 0 {
		t.Errorf("pushes %d, replacements %d", w.cl.pushes, w.ledger.replaced)
	}
}

// A ledger the replacement does not fit is refused before the push too.
func TestDeleteEndpointLedgerSizeRefusalBeforeAnyPush(t *testing.T) {
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	w.dd.Ledger = &sizedLedger{lockLedger: w.ledger, max: 10}
	_, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
		return err
	})
	if !errors.Is(err, policyapply.ErrValueTooLarge) || w.cl.pushes != 0 || w.ledger.replaced != 0 {
		t.Fatalf("err %v, pushes %d, replacements %d", err, w.cl.pushes, w.ledger.replaced)
	}
}

// Removing an endpoint that would change another endpoint's template is refused, and run is not called.
func TestDeleteEndpointRefusesAChangedOtherTemplate(t *testing.T) {
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	// Lower the list set in force from a different group file, so that the templates of the others differ from the
	// ones the file in force lowers to.
	gf, err := listset.DecodeGroups(w.rcv)
	if err != nil {
		t.Fatal(err)
	}
	gf.Rules = append(gf.Rules, listset.FileRule{Verbs: []listset.Verb{listset.Mail}, From: "ops", To: "dev"})
	ls, err := listset.Lower(gf, threeEndpoints)
	if err != nil {
		t.Fatal(err)
	}
	ls.Base = w.ls.Base
	unlock, err := w.ledger.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = w.ledger.ReplaceInForce(context.Background(), w.rec.Generation, w.rec, policyapply.InForceDetail{JWT: "jwt-in-force", ListSet: &ls, Received: w.rcv})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	w.ledger.replaced = 0
	_, err = deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(context.Context, DeleteWriteFunc) error {
		t.Error("run was called")
		return nil
	})
	var tc *listset.TemplateChangeError
	if !errors.As(err, &tc) || !tc.Leave {
		t.Fatalf("err = %v", err)
	}
	if w.cl.pushes != 0 || w.ledger.replaced != 0 || w.ledger.locked {
		t.Errorf("pushes %d, replacements %d, locked %v", w.cl.pushes, w.ledger.replaced, w.ledger.locked)
	}
}

func TestDeleteEndpointRunErrorWithoutWrite(t *testing.T) {
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	boom := errors.New("boom")
	res, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(context.Context, DeleteWriteFunc) error { return boom })
	if err != boom || !reflect.DeepEqual(res, DeleteEndpointResult{}) {
		t.Fatalf("err %v, result %+v", err, res)
	}
	if w.rem.calls != 0 || w.cl.pushes != 0 || w.ledger.replaced != 0 || w.ledger.locked {
		t.Errorf("removes %d, pushes %d, replacements %d, locked %v", w.rem.calls, w.cl.pushes, w.ledger.replaced, w.ledger.locked)
	}
	// A run that returns nil without writing gives a zero result and no error.
	res, err = deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(context.Context, DeleteWriteFunc) error { return nil })
	if err != nil || !reflect.DeepEqual(res, DeleteEndpointResult{}) {
		t.Fatalf("err %v, result %+v", err, res)
	}
}

type watchRemover struct {
	*fakeRemover
	seen func(string)
}

func (r watchRemover) RemoveEndpoint(ctx context.Context, sender, user string, at time.Time, committed []string, gone bool, kept []string,
	owed policyapply.OwedRevocations) (string, bool, error) {
	r.seen("read")
	return r.fakeRemover.RemoveEndpoint(ctx, sender, user, at, committed, gone, kept, owed)
}

// The account write of a delete is made under the key-store lock that revoke takes, inside the ledger lock.
func TestDeleteEndpointHoldsTheKeyStoreLockAcrossTheWrite(t *testing.T) {
	ctx := context.Background()
	write := func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
		return err
	}
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	keys := &lockedKeys{fakeKeys: w.keys, ledger: w.ledger}
	got := map[string]bool{}
	seen := func(step string) { got[step] = got[step] || keys.held }
	w.dd.Keys, w.dd.Remover, w.dd.Cluster = keys, watchRemover{w.rem, seen}, watchCluster{w.cl, seen}
	if _, err := deleteHeld(ctx, w.dd, "acme.dev.c", w.rec.Generation, write); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"read", "push", "proof"} {
		if !got[step] {
			t.Errorf("%s ran without the key-store lock", step)
		}
	}
	if keys.held || keys.outOrder {
		t.Errorf("still held %v, taken outside the ledger lock %v", keys.held, keys.outOrder)
	}

	w = newDeleteWorld(t, threeEndpoints, "s1", "s2")
	busy := errors.New("busy")
	w.dd.Keys = &lockedKeys{fakeKeys: w.keys, ledger: w.ledger, err: busy}
	if _, err := deleteHeld(ctx, w.dd, "acme.dev.c", w.rec.Generation, write); !errors.Is(err, busy) || w.rem.calls != 0 || w.cl.pushes != 0 {
		t.Errorf("lock held elsewhere: err %v, account read %d times, pushes %d", err, w.rem.calls, w.cl.pushes)
	}
}

// A delete lowers the endpoints in force less its own, and no other: one that only the directory lists (created with
// the policy switch off) has no scoped key, so someone else's delete must not commit it. The next apply adds it.
func TestDeleteEndpointLeavesADirectoryOnlyEndpointToApply(t *testing.T) {
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	if _, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, writeOnce); err != nil {
		t.Fatal(err)
	}
	ls, _, _ := w.ledger.InForceListSet()
	if got := senders(ls, t); !slices.Equal(got, []string{"acme.dev.a", "acme.ops.b"}) {
		t.Errorf("senders in force %v", got)
	}
}

func writeOnce(ctx context.Context, write DeleteWriteFunc) error {
	_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
	return err
}

// recordWorld is a delete world whose committed record carries the scoped keys of threeEndpoints.
func recordWorld(t *testing.T) (w *deleteWorld, committed string) {
	t.Helper()
	w = newDeleteWorld(t, threeEndpoints, "s1", "s2")
	committed = w.keyedToken(t, threeEndpoints...)
	w.commit(committed)
	w.dd.Ledger = w.ledger
	return w, committed
}

// serversHold makes the servers agree on have, and the remover sign pushed from it (done when pushed is "").
func (w *deleteWorld) serversHold(have, pushed string) {
	w.cl = newFakeCluster(have, "s1", "s2")
	w.dd.Cluster = w.cl
	w.rem.from, w.rem.tok, w.rem.done = have, pushed, false
	if pushed == "" {
		w.rem.tok, w.rem.done = have, true
	}
}

// A delete makes the record it writes the new baseline, so it refuses, as a create does, a record that lost another
// endpoint's scoped key.
func TestDeleteEndpointRefusesARecordThatLostWhatMashPutThere(t *testing.T) {
	const target = "acme.dev.c"
	for _, tc := range []struct {
		name, want string
		lose       func(t *testing.T, w *deleteWorld)
	}{
		{"another endpoint's key", "acme.ops.b: its scoped key is missing", func(t *testing.T, w *deleteWorld) {
			w.serversHold(w.keyedToken(t, "acme.dev.a", target), w.keyedToken(t, "acme.dev.a"))
		}},
		{"another endpoint's key, on a rerun", "acme.ops.b: its scoped key is missing", func(t *testing.T, w *deleteWorld) {
			w.serversHold(w.keyedToken(t, "acme.dev.a"), "")
		}},
		{"the target's key, its user key not revoked", "acme.dev.c: its scoped key is missing", func(t *testing.T, w *deleteWorld) {
			w.serversHold(w.keyedToken(t, "acme.dev.a", "acme.ops.b"), "")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, committed := recordWorld(t)
			w.serversHold(committed, w.keyedToken(t, "acme.dev.a", "acme.ops.b"))
			tc.lose(t, w)
			_, err := deleteHeld(context.Background(), w.dd, target, w.rec.Generation, writeOnce)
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

// With the target's key file missing, only the keys the removal takes are compared: another tool's key under its name
// does not stop the delete, and the target's own key still does (#2983).
func TestDeleteEndpointLostKeyIgnoresAnotherToolsKey(t *testing.T) {
	const target = "acme.dev.c"
	for _, lost := range []bool{false, true} {
		w, committed := recordWorld(t)
		ac, err := jwt.DecodeAccountClaims(committed)
		must(t, err)
		// The target's key has the template mash writes, so the removal takes it and not the other tool's.
		c, err := listset.Compile(w.ls)
		must(t, err)
		i := slices.IndexFunc(c.Endpoints, func(e listset.EndpointTemplate) bool { return e.Sender == target })
		own, err := w.keys.EndpointKey(target, false)
		must(t, err)
		mine := jwt.NewUserScope()
		mine.Key, err = own.PublicKey()
		must(t, err)
		mine.Role, mine.Template.Permissions = target, c.Endpoints[i].Permissions
		ac.SigningKeys.AddScopedSigner(mine)
		asCommitted, err := ac.Encode(w.op) // without the other tool's key
		must(t, err)
		kp, err := nkeys.CreateAccount()
		must(t, err)
		other := jwt.NewUserScope()
		other.Key, err = kp.PublicKey()
		must(t, err)
		other.Role = target
		other.Template.Pub.Allow.Add("other.tool")
		ac.SigningKeys.AddScopedSigner(other)
		withOther, err := ac.Encode(w.op)
		must(t, err)
		w.commit(withOther)
		w.dd.Ledger = w.ledger
		have := asCommitted // the other tool's key is gone from the servers
		if lost {
			have = w.keyedToken(t, "acme.dev.a", "acme.ops.b")
		}
		w.serversHold(have, w.keyedToken(t, "acme.dev.a", "acme.ops.b"))
		delete(w.keys.made, target)
		_, err = deleteHeld(context.Background(), w.dd, target, w.rec.Generation, writeOnce)
		var re *CreateRecordError
		switch {
		case !lost && (err != nil || w.cl.pushes != 1):
			t.Fatalf("err %v, pushes %d", err, w.cl.pushes)
		case lost && (!errors.As(err, &re) || !strings.Contains(err.Error(), target+": its scoped key is missing") || w.cl.pushes != 0):
			t.Fatalf("err %v, pushes %d", err, w.cl.pushes)
		}
	}
}

// A rerun after a proved push whose record was not replaced: the target's own key is gone and its user key revoked.
// That is the removal itself, not a loss.
func TestDeleteEndpointRerunAllowsItsOwnFinishedRemoval(t *testing.T) {
	w, _ := recordWorld(t)
	u, _ := nkeys.CreateUser()
	user, _ := u.PublicKey()
	ac, err := jwt.DecodeAccountClaims(w.keyedToken(t, "acme.dev.a", "acme.ops.b"))
	if err != nil {
		t.Fatal(err)
	}
	ac.Revoke(user)
	have, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	w.serversHold(have, "")
	w.issued.recs = []store.Issued{{PublicKey: user}}
	res, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{user}, time.Now(), func(context.Context) error { return nil })
		return err
	})
	if err != nil || !res.Done || w.ledger.replaced != 1 {
		t.Fatalf("err %v, %+v, replaced %d", err, res, w.ledger.replaced)
	}
}

// An endpoint in force whose scoped key neither the key store nor the record in force names is refused before any push:
// nothing says which key of the account to remove. With the key back the same delete goes through.
func TestDeleteEndpointRefusesAnUnknownKeyOfAnEndpointInForce(t *testing.T) {
	const target = "acme.dev.c"
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2") // its record in force names no scoped key
	w.serversHold(w.agreed, w.accountToken(t, 1))
	w.keys.made = nil
	_, err := deleteHeld(context.Background(), w.dd, target, w.rec.Generation, writeOnce)
	var ke *CreateKeyError
	if !errors.As(err, &ke) || !ke.Missing || ke.Sender != target {
		t.Fatalf("err = %v", err)
	}
	if w.cl.pushes != 0 || w.ledger.replaced != 0 {
		t.Fatalf("pushes %d, replacements %d", w.cl.pushes, w.ledger.replaced)
	}
	if _, err := w.keys.EndpointKey(target, true); err != nil {
		t.Fatal(err)
	}
	if _, err := deleteHeld(context.Background(), w.dd, target, w.rec.Generation, writeOnce); err != nil {
		t.Fatal(err)
	}
}

// An endpoint that is not in force and has no scoped key is deleted: one push, which revokes its user key.
func TestDeleteEndpointNotInForceNeedsNoKey(t *testing.T) {
	w, committed := recordWorld(t)
	w.serversHold(committed, w.keyedToken(t, threeEndpoints...))
	if _, ok := w.keys.made["acme.dev.off"]; ok {
		t.Fatal("the key store holds a key for it")
	}
	before, _, _ := w.ledger.InForceListSet()
	res, err := deleteHeld(context.Background(), w.dd, "acme.dev.off", w.rec.Generation, writeOnce)
	if err != nil || res.Done || w.cl.pushes != 1 || w.ledger.replaced != 1 {
		t.Fatalf("err %v, %+v, pushes %d, replacements %d", err, res, w.cl.pushes, w.ledger.replaced)
	}
	after, _, _ := w.ledger.InForceListSet()
	if got, want := senders(after, t), senders(before, t); !slices.Equal(got, want) {
		t.Errorf("senders in force %v, want %v", got, want)
	}
}
