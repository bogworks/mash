package endpoint

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
)

// restored is a client that holds, for b, a record with another key at a revision above the stream's: what it read
// before the directory was restored from an older copy.
func restored(t *testing.T) (f *fixture, a *Endpoint, lost string) {
	t.Helper()
	f = newFixture(t, "a", "b")
	a = f.client(t, "a")
	lost = newFormIdentity(t).User
	rec := f.record(t, tkey("b"))
	rec.User = lost
	a.learn(map[string]recordResult{tkey("b"): {rec: rec, rev: 1000}})
	return f, a, lost
}

// holds checks the key held for b and that it is the only one of the two that names b.
func holds(t *testing.T, a *Endpoint, key, not string) {
	t.Helper()
	a.mu.RLock()
	defer a.mu.RUnlock()
	if got := a.dir[tkey("b")].User; got != key {
		t.Errorf("the cache holds key %q for b, want %q", got, key)
	}
	if a.byUser[key] != tkey("b") {
		t.Errorf("the key held names %q", a.byUser[key])
	}
	if n, ok := a.byUser[not]; ok {
		t.Errorf("the other key names %q", n)
	}
}

// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadRecipientTakesARestoredRecord(t *testing.T) {
	f, a, lost := restored(t)
	a.mu.Lock()
	delete(a.learnedOutside, tkey("b"))
	a.mu.Unlock()
	if err := a.ReloadRecipient(context.Background(), tkey("b")); err != nil {
		t.Fatal(err)
	}
	holds(t, a, f.users["b"], lost)
	a.mu.RLock()
	defer a.mu.RUnlock()
	if rev := a.dirRev[tkey("b")]; rev == 0 || rev >= 1000 {
		t.Errorf("revision %d, want the stream's", rev)
	}
	if _, ok := a.learnedOutside[tkey("b")]; !ok {
		t.Error("the key is not marked as learned outside the poll")
	}
}

// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadRecipientFailsWhenTheRereadGivesNoRecord(t *testing.T) {
	f, a, lost := restored(t)
	failure := errors.New("read failed")
	a.freshRead = func(context.Context, string) recordResult { return recordResult{err: failure} }
	if err := a.ReloadRecipient(context.Background(), tkey("b")); !errors.Is(err, failure) {
		t.Errorf("failed read: %v", err)
	}
	holds(t, a, lost, f.users["b"])

	a.freshRead = func(context.Context, string) recordResult {
		return recordResult{err: jetstream.ErrKeyDeleted, gone: true}
	}
	var unknown *NoEndpointError
	if err := a.ReloadRecipient(context.Background(), tkey("b")); !errors.As(err, &unknown) {
		t.Errorf("gone: %v", err)
	}
	forgotten(t, a, lost, f.users["b"])
}

// The cache moves between the two reads.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadRecipientWhenTheCacheMovesDuringTheReread(t *testing.T) {
	f, a, lost := restored(t)
	concurrent := newFormIdentity(t).User
	rec := f.record(t, tkey("b"))
	rec.User = concurrent
	h := func() { a.learn(map[string]recordResult{tkey("b"): {rec: rec, rev: 1001}}) }
	rereadHook.Store(&h)
	t.Cleanup(func() { rereadHook.Store(nil) })
	if err := a.ReloadRecipient(context.Background(), tkey("b")); err != nil {
		t.Errorf("a newer record was installed: %v", err)
	}
	holds(t, a, concurrent, f.users["b"])
	holds(t, a, concurrent, lost)

	// A load that dropped the record: nothing current is held.
	h = func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.byUser, concurrent)
		delete(a.dir, tkey("b"))
		delete(a.dirRev, tkey("b"))
	}
	if err := a.ReloadRecipient(context.Background(), tkey("b")); err == nil {
		t.Error("the record was dropped during the reread: no error")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if _, ok := a.dir[tkey("b")]; ok {
		t.Error("the reread installed over the concurrent load")
	}
}

// A context that ends while Prompt waits to register the send: nothing is published. Without EndDiscoveryWithContext,
// as `mash prompt` has it, the prompt is published as before.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestPromptPublishesNothingWhenTheContextEndedBeforeThePublish(t *testing.T) {
	f := newFixture(t, "a", "b")
	subj := mustSubj(taddr("b")).Prompt
	peer := f.e.Conn(t, f.e.AdminCreds)
	arrived, err := peer.SubscribeSync(subj)
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, ends := range []bool{true, false} {
		ep, err := OpenClientWith(context.Background(), f.cfg("a"), ClientOptions{EndDiscoveryWithContext: ends})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ep.Close)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ep.refusals.markDirty(subj) // begin runs its barrier first, and the context ends during it
		flush := ep.refusals.flush
		ep.refusals.flush = func(c context.Context) error {
			cancel()
			return flush(c)
		}
		var out bytes.Buffer
		err = ep.Prompt(ctx, subj, "x", &out)
		if ctx.Err() == nil {
			t.Fatal("the barrier did not run: nothing was tested")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("ends %v: %v", ends, err)
		}
		var unsent *PromptUnsentError
		if errors.As(err, &unsent) != ends {
			t.Errorf("ends %v: %v", ends, err)
		}
		if err := ep.Conn().Flush(); err != nil {
			t.Fatal(err)
		}
		if err := peer.Flush(); err != nil {
			t.Fatal(err)
		}
		n, _, err := arrived.Pending()
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{true: 0, false: 1}[ends]; n != want {
			t.Errorf("ends %v: %d requests arrived, want %d", ends, n, want)
		}
		if n := ep.refusals.pending(); n != 0 {
			t.Errorf("ends %v: %d waiters left", ends, n)
		}
		ep.refusals.mu.Lock()
		dirty := ep.refusals.dirty[subj]
		ep.refusals.mu.Unlock()
		// The barrier failed, so the mark set above is kept; only a published prompt adds one.
		if want := map[bool]int{true: 1, false: 2}[ends]; dirty != want {
			t.Errorf("ends %v: the subject has %d marks, want %d", ends, dirty, want)
		}

		// The context ends while another send's barrier is waited for: begin itself fails.
		ep.refusals.mu.Lock()
		ep.refusals.gates[subj] = make(chan struct{})
		ep.refusals.mu.Unlock()
		err = ep.Prompt(ctx, subj, "x", &out)
		if !errors.Is(err, context.Canceled) || errors.As(err, &unsent) != ends {
			t.Errorf("ends %v, waiting: %v", ends, err)
		}
	}
}

// forgotten checks that no record is held for b and that neither key names it.
func forgotten(t *testing.T, a *Endpoint, keys ...string) {
	t.Helper()
	a.mu.RLock()
	if _, ok := a.dir[tkey("b")]; ok {
		t.Error("the record of b is still held")
	}
	for _, k := range keys {
		if n, ok := a.byUser[k]; ok {
			t.Errorf("a key still names %q", n)
		}
	}
	a.mu.RUnlock()
	for _, p := range a.Who() {
		if flatOf(p.Record) == tkey("b") {
			t.Error("Who still lists b")
		}
	}
}

// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadRecipientForgetsARemovedRecord(t *testing.T) {
	for name, remove := range map[string]func(t *testing.T, f *fixture){
		"deleted": func(t *testing.T, f *fixture) {
			if err := f.adm.Deprovision(context.Background(), taddr("b")); err != nil {
				t.Fatal(err)
			}
		},
		"absent": func(t *testing.T, _ *fixture) {
			h := func(string) error { return jetstream.ErrKeyNotFound }
			fetchRecordHook.Store(&h)
			t.Cleanup(func() { fetchRecordHook.Store(nil) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "a", "b")
			a := f.client(t, "a")
			if err := a.ReloadRecipient(context.Background(), tkey("b")); err != nil {
				t.Fatal(err)
			}
			holds(t, a, f.users["b"], "")
			remove(t, f)
			var unknown *NoEndpointError
			if err := a.ReloadRecipient(context.Background(), tkey("b")); !errors.As(err, &unknown) {
				t.Fatalf("%v", err)
			}
			forgotten(t, a, f.users["b"])
		})
	}
}
