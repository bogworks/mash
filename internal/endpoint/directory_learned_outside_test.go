package endpoint

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// A record removed with no marker (a raw message delete) while a new key is added leaves the message count flat. When
// reloadSender learns the new key before the poll's one-message step, the step must not take the insertion for a
// replacement: it returns an error so the full load runs, which drops the removed record.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestLoadDirectoryNewestLearnedOutsideKeyIsNotAReplacement(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	a.mu.RLock()
	_, held := a.dir[tkey("b")]
	n := len(a.learnedOutside)
	a.mu.RUnlock()
	if !held {
		t.Fatal("b is not held after the full load")
	}
	if n != 0 {
		t.Fatalf("learnedOutside holds %d keys after the full load, want 0", n)
	}

	// ghost stands for a record the stream lost with no marker (a raw message delete): the cache still holds it.
	ghost := tkey("ghost")
	a.learn(map[string]recordResult{ghost: {rec: lrRecord(f.users["b"])}})
	f.add(t, "c") // a new key in the same interval
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cur := f.record(t, tkey("c"))
	if ok, _, _ := a.reloadSender(sap.SenderHeader{V: 1, User: cur.User, Name: tkey("c")}); !ok {
		t.Fatal("reloadSender did not install c")
	}
	err = a.loadDirectoryNewest(ctx, st.LastSeq, false)
	if err == nil || !strings.Contains(err.Error(), "learned outside the poll") {
		t.Fatalf("the one-message step returned %v, want the learned-outside error", err)
	}
	if err := a.loadDirectory(ctx); err != nil { // what the poller does next
		t.Fatal(err)
	}
	a.mu.RLock()
	_, stillB := a.dir[ghost]
	_, hasC := a.dir[tkey("c")]
	n = len(a.learnedOutside)
	a.mu.RUnlock()
	if stillB {
		t.Error("the record removed with no marker is still trusted after the full load")
	}
	if !hasC {
		t.Error("c is missing after the full load")
	}
	if n != 0 {
		t.Errorf("learnedOutside holds %d keys after the full load, want 0", n)
	}
}

// A held key loaded by a full load is not in learnedOutside, so a replacement of it is still applied by the
// one-message step.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestLoadDirectoryNewestReplacesAKeyFromTheFullLoad(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	role := "reviewer"
	if _, err := f.adm.SetMeta(ctx, taddr("b"), admin.MetaUpdate{Role: &role}); err != nil {
		t.Fatal(err)
	}
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.loadDirectoryNewest(ctx, st.LastSeq, false); err != nil {
		t.Fatalf("a replacement of a key from the full load: %v", err)
	}
	a.mu.RLock()
	got := a.dir[tkey("b")].Role
	a.mu.RUnlock()
	if got != role {
		t.Errorf("b's role = %q, want %q", got, role)
	}
}

// A key installed by learn (ensureRecord), not by reloadSender, is marked the same way: the one-message step refuses
// to take the insertion for a replacement.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestLoadDirectoryNewestKeyLearnedByLearnIsNotAReplacement(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	ghost := tkey("ghost")
	a.learn(map[string]recordResult{ghost: {rec: lrRecord(f.users["b"])}})
	f.add(t, "c")
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.learn(map[string]recordResult{tkey("c"): {rec: f.record(t, tkey("c"))}})
	err = a.loadDirectoryNewest(ctx, st.LastSeq, false)
	if err == nil || !strings.Contains(err.Error(), "learned outside the poll") {
		t.Fatalf("the one-message step returned %v, want the learned-outside error", err)
	}
}

// A partial full load leaves the markers (the poller keeps its previous state and asks again); the next fully
// successful load clears them.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestLoadDirectoryPartialLoadKeepsLearnedOutsideMarkers(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	a.learn(map[string]recordResult{tkey("ghost"): {rec: lrRecord(f.users["b"])}})
	marked := func() int {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return len(a.learnedOutside)
	}
	if marked() != 1 {
		t.Fatalf("learnedOutside holds %d keys after learn, want 1", marked())
	}
	var failing atomic.Bool
	failing.Store(true)
	setFetchHook(t, func(key string) error {
		if key == tkey("b") && failing.Load() {
			return errors.New("timeout")
		}
		return nil
	})
	err := a.loadDirectory(ctx)
	var pe *partialLoadError
	if !errors.As(err, &pe) {
		t.Fatalf("loadDirectory returned %v, want a partialLoadError", err)
	}
	if n := marked(); n != 1 {
		t.Fatalf("learnedOutside holds %d keys after a partial load, want 1", n)
	}
	failing.Store(false)
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	if n := marked(); n != 0 {
		t.Fatalf("learnedOutside holds %d keys after a full load, want 0", n)
	}
}

// LoadDirectory installs what a partial load read and reports no error; another failure is still returned.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestLoadDirectoryPartialLoadIsNotAnError(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	f.add(t, "c")
	setFetchHook(t, func(key string) error {
		if key == tkey("b") {
			return errors.New("timeout")
		}
		return nil
	})
	if err := a.LoadDirectory(context.Background()); err != nil {
		t.Fatalf("LoadDirectory with one record unread: %v", err)
	}
	a.mu.RLock()
	_, known := a.dir[tkey("c")]
	a.mu.RUnlock()
	if !known {
		t.Error("c, whose record could be read, is not known")
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.LoadDirectory(ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("LoadDirectory with an ended context returned %v, want context.Canceled", err)
	}
}

// A key marked again while a full load runs keeps its marker: the load may have read the key before that install,
// so clearing it would let a flat-count step take the insertion for a replacement (a generation per mark).
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestLoadDirectoryKeepsAKeyMarkedAgainDuringTheLoad(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	k := tkey("b")
	a.mu.Lock()
	a.markLearnedOutside(k)
	first := a.learnedOutside[k]
	a.mu.Unlock()

	var once atomic.Bool
	setFetchHook(t, func(key string) error {
		if key == k && once.CompareAndSwap(false, true) {
			a.mu.Lock()
			a.markLearnedOutside(k) // reloadSender or learn installs k again while the load runs
			a.mu.Unlock()
		}
		return nil
	})
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	if !once.Load() {
		t.Fatal("the load never read b, so the hook did not run")
	}
	a.mu.RLock()
	gen, still := a.learnedOutside[k]
	a.mu.RUnlock()
	if !still {
		t.Fatal("the full load cleared a marker that was set again during the load")
	}
	if gen <= first {
		t.Fatalf("the marker has generation %d, want one above %d", gen, first)
	}

	role := "reviewer" // a flat-count change of the held key
	if _, err := f.adm.SetMeta(ctx, taddr("b"), admin.MetaUpdate{Role: &role}); err != nil {
		t.Fatal(err)
	}
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = a.loadDirectoryNewest(ctx, st.LastSeq, false)
	if err == nil || !strings.Contains(err.Error(), "learned outside the poll") {
		t.Fatalf("the one-message step returned %v, want the learned-outside error", err)
	}
	if err := a.loadDirectory(ctx); err != nil { // the next full load, with no mark during it, clears it
		t.Fatal(err)
	}
	a.mu.RLock()
	n := len(a.learnedOutside)
	a.mu.RUnlock()
	if n != 0 {
		t.Errorf("learnedOutside holds %d keys after a quiet full load, want 0", n)
	}
}

// A key that something else read before the poll counted its message is one that message did not replace: when an older
// record then goes with no marker, the count is flat, and the step must not take the key for a replacement.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestPollerStepDropsAPurgedRecordAfterAnotherRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gap     bool // the key is put after the step's state read, so that the step's own full load installs it
		reloads int
	}{
		{"one reload", false, 1},
		{"two reloads", false, 2},
		{"put between the state read and the load", true, 0},
		{"put and reload between the state read and the load", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "a", "b")
			a := f.client(t, "a")
			ctx := context.Background()
			p := NewDirPoller(nil, nil)
			step := func(state func(context.Context) (DirState, error)) {
				t.Helper()
				if _, err := p.TickStep(ctx, state, a.loadDirectory, a.loadDirectoryNewest); err != nil {
					t.Fatal(err)
				}
			}
			held := func(name string) bool {
				a.mu.RLock()
				defer a.mu.RUnlock()
				_, ok := a.dir[tkey(name)]
				return ok
			}
			put := func() {
				t.Helper()
				f.add(t, "c")
				for range tc.reloads {
					if err := a.Reload(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.gap { // the poller's first step always loads in full
				step(func(ctx context.Context) (DirState, error) {
					st, err := a.directoryState(ctx)
					put()
					return st, err
				})
			} else {
				step(a.directoryState)
				put()
			}
			js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
			if err != nil {
				t.Fatal(err)
			}
			st, err := js.Stream(ctx, "KV_"+store.DirectoryBucket)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Purge(ctx,
				jetstream.WithPurgeSubject("$KV."+store.DirectoryBucket+"."+tkey("b"))); err != nil {
				t.Fatal(err)
			}
			if !held("b") {
				t.Fatal("b is not held before the step")
			}
			step(a.directoryState)
			if held("b") {
				t.Error("the purged record is still trusted after the poller's step")
			}
			if !held("c") {
				t.Error("c is missing")
			}
		})
	}
}
