package endpoint

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// purge removes a record from the directory stream with no delete marker.
func (f *fixture) purge(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	st, err := js.Stream(ctx, "KV_"+store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	subj := "$KV." + store.DirectoryBucket + "." + tkey(name)
	if err := st.Purge(ctx, jetstream.WithPurgeSubject(subj)); err != nil {
		t.Fatal(err)
	}
}

// holdRead holds the first read of name after it was answered, until release.
func holdRead(t *testing.T, name string) (*heldAt, *atomic.Int32) {
	t.Helper()
	held, reads := newHeldAt(t), &atomic.Int32{}
	setAfterFetchHook(t, func(key string) {
		if key == tkey(name) {
			reads.Add(1)
			held.pass()
		}
	})
	return held, reads
}

// A read of one record that ends after a full load does not put back a record purged before that load; when the record
// is still there, it is read again and held. NEEDS A NATS SERVER (testenv.Start, in process).
func TestReadThatEndsAfterAFullLoad(t *testing.T) {
	ctx := context.Background()
	for _, purged := range []bool{true, false} {
		for _, reader := range []string{"recipient", "sender", "senders", "s5"} {
			name := reader + "/kept"
			if purged {
				name = reader + "/purged"
			}
			t.Run(name, func(t *testing.T) {
				f := newFixture(t, "a", "b")
				a := f.leanClient(t, "a", ClientOptions{Inbox: true})
				var read func() error
				switch reader {
				case "recipient":
					read = func() error { return a.ReloadRecipient(ctx, tkey("b")) }
				case "sender":
					read = func() error {
						a.reloadSender(sap.SenderHeader{V: 1, User: f.users["b"], Name: tkey("b")})
						return nil
					}
				case "senders":
					if _, err := f.client(t, "b").Send(ctx, tdot("a"), "hello", 0); err != nil {
						t.Fatal(err)
					}
					s, err := a.inbox(ctx)
					if err != nil {
						t.Fatal(err)
					}
					raw, err := a.getFrom(s)(ctx, 1)
					if err != nil {
						t.Fatal(err)
					}
					read = func() error { return a.loadSenders(ctx, []*jetstream.RawStreamMsg{raw}) }
				case "s5":
					read = func() error { a.ensureRecord(ctx, tkey("b")); return nil }
				}
				held, reads := holdRead(t, "b")
				out := held.start(t, read)
				if purged {
					f.purge(t, "b")
				}
				if err := a.loadDirectory(ctx); err != nil {
					t.Fatal(err)
				}
				if !purged { // the load holds b itself: forget it, so that only the held read can give it
					a.installDirectory(nil)
				}
				held.release()
				err := <-out
				var unknown *NoEndpointError
				switch {
				case purged && reader == "recipient":
					if !errors.As(err, &unknown) {
						t.Errorf("%v, want a NoEndpointError", err)
					}
				case err != nil:
					t.Error(err)
				}
				if listed(a, "b") == purged {
					t.Errorf("b listed: %v", purged)
				}
				// The held read, then when the record is there the load's read and the second one.
				if n := reads.Load(); !purged && n != 3 {
					t.Errorf("%d reads of b, want 3", n)
				}
			})
		}
	}
}

// A record that a full load passes at every read is not installed, and is read learnRounds times.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReadPassedByAFullLoadEveryTime(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "a", "b")
	a := f.leanClient(t, "a", ClientOptions{})
	reads := 0
	setAfterFetchHook(t, func(key string) {
		if key == tkey("b") {
			reads++
			a.installDirectory(nil)
		}
	})
	err := a.ReloadRecipient(ctx, tkey("b"))
	if err == nil || err.Error() != changedWhileRead(tkey("b")).Error() {
		t.Errorf("%v", err)
	}
	if reads != learnRounds {
		t.Errorf("%d reads, want %d", reads, learnRounds)
	}
	if listed(a, "b") {
		t.Error("b was installed")
	}
}

// pollOneNew adds the endpoint name and installs it with the one-message load of a poll.
func pollOneNew(t *testing.T, f *fixture, a *Endpoint, name string) {
	t.Helper()
	ctx := context.Background()
	f.add(t, name)
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.loadDirectoryNewest(ctx, st.LastSeq, true); err != nil {
		t.Fatal(err)
	}
}

// A full load that a one-message load passed is made again, so what it saw is not lost.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestFullLoadPassedByAOneMessageLoad(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	f.purge(t, "b")
	held := newHeldAt(t)
	hook := held.pass
	rereadHook.Store(&hook)
	t.Cleanup(func() { rereadHook.Store(nil) })
	full := held.start(t, func() error { return a.loadDirectory(ctx) })
	pollOneNew(t, f, a, "c")
	held.release()
	if err := <-full; err != nil {
		t.Errorf("the full load: %v", err)
	}
	if listed(a, "b") {
		t.Error("the purged record is still listed")
	}
	if !listed(a, "c") {
		t.Error("the new endpoint is not listed")
	}
}

// A full load that a one-message load passes every time gives up, installs nothing and keeps the markers.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestFullLoadPassedEveryTimeGivesUp(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.markLearnedOutside(tkey("b"))
	loads := a.fullLoads
	a.mu.Unlock()
	rounds := 0
	hook := func() {
		rounds++
		a.mu.Lock()
		defer a.mu.Unlock()
		a.loadStarted++ // as a one-message load that began now and was installed
		a.loadInstalled = a.loadStarted
	}
	rereadHook.Store(&hook)
	t.Cleanup(func() { rereadHook.Store(nil) })
	if err := a.loadDirectory(ctx); !errors.Is(err, errDirectoryMoved) {
		t.Errorf("%v, want errDirectoryMoved", err)
	}
	if rounds != learnRounds {
		t.Errorf("%d rounds, want %d", rounds, learnRounds)
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.fullLoads != loads {
		t.Errorf("%d loads installed, want none", a.fullLoads-loads)
	}
	if _, marked := a.learnedOutside[tkey("b")]; !marked {
		t.Error("a marker was cleared")
	}
}
