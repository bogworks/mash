package endpoint

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// heldAt is a hook that holds the first one who reaches it until release.
type heldAt struct {
	hit, open chan struct{}
	first     atomic.Bool
	opened    sync.Once
}

func newHeldAt(t *testing.T) *heldAt {
	h := &heldAt{hit: make(chan struct{}), open: make(chan struct{})}
	t.Cleanup(h.release)
	return h
}

func (h *heldAt) release() { h.opened.Do(func() { close(h.open) }) }

func (h *heldAt) pass() {
	if h.first.CompareAndSwap(false, true) {
		close(h.hit)
		<-h.open
	}
}

// start runs load and returns once it is held.
func (h *heldAt) start(t *testing.T, load func() error) <-chan error {
	t.Helper()
	out := make(chan error, 1)
	go func() { out <- load() }()
	select {
	case <-h.hit:
	case err := <-out:
		t.Fatalf("the load was not held: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the load was not held")
	}
	return out
}

func listed(e *Endpoint, name string) bool {
	for _, p := range e.Who() {
		if flatOf(p.Record) == tkey(name) {
			return true
		}
	}
	return false
}

// A full load that listed the keys before a later load did installs nothing after it, and says of no failed read.
func TestLoadDirectoryOlderSnapshotIsNotInstalled(t *testing.T) {
	for _, newer := range []string{"full", "newest"} {
		t.Run(newer, func(t *testing.T) {
			f := newFixture(t, "a", "b")
			a := f.client(t, "a")
			ctx := context.Background()
			if err := a.loadDirectory(ctx); err != nil {
				t.Fatal(err)
			}
			fail := func(key string) error {
				if key == tkey("b") {
					return errors.New("no read")
				}
				return nil
			}
			fetchRecordHook.Store(&fail)
			t.Cleanup(func() { fetchRecordHook.Store(nil) })
			held := newHeldAt(t)
			hook := held.pass
			rereadHook.Store(&hook)
			t.Cleanup(func() { rereadHook.Store(nil) })
			// Marked before the older load takes its snapshot of the markers.
			a.mu.Lock()
			a.markLearnedOutside(tkey("b"))
			a.mu.Unlock()
			older := held.start(t, func() error { return a.loadDirectory(ctx) })
			fetchRecordHook.Store(nil)

			f.add(t, "c")
			if newer == "full" {
				if err := a.loadDirectory(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				st, err := a.directoryState(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := a.loadDirectoryNewest(ctx, st.LastSeq, true); err != nil {
					t.Fatal(err)
				}
			}
			held.release()
			if err := <-older; err != nil {
				t.Errorf("the older load: %v", err)
			}
			if !listed(a, "c") {
				t.Error("the older load dropped the new endpoint")
			}
			// Only after the one-message load: a newer full load has cleared the marker itself, rightly.
			if newer == "newest" {
				a.mu.RLock()
				_, marked := a.learnedOutside[tkey("b")]
				a.mu.RUnlock()
				if !marked {
					t.Error("the older load cleared a marker")
				}
			}
		})
	}
}

// The one-message load that began before an installed full load does not put a removed endpoint back.
func TestLoadDirectoryNewestOlderThanAFullLoadIsNotInstalled(t *testing.T) {
	f := newFixture(t, "a")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	f.add(t, "c")
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	held := newHeldAt(t)
	hook := func(string) error { held.pass(); return nil }
	fetchRecordHook.Store(&hook)
	t.Cleanup(func() { fetchRecordHook.Store(nil) })
	// The hook is reached after the message was read.
	older := held.start(t, func() error { return a.loadDirectoryNewest(ctx, st.LastSeq, true) })
	if err := f.adm.Deprovision(ctx, taddr("c")); err != nil {
		t.Fatal(err)
	}
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	held.release()
	if err := <-older; err != nil {
		t.Errorf("the older load: %v", err)
	}
	if listed(a, "c") {
		t.Error("the older load put the removed endpoint back")
	}
}

// Loads one after the other all install.
func TestLoadDirectoryOneAfterTheOther(t *testing.T) {
	f := newFixture(t, "a")
	a := f.client(t, "a")
	ctx := context.Background()
	load := func(want bool) {
		t.Helper()
		if err := a.loadDirectory(ctx); err != nil {
			t.Fatal(err)
		}
		if listed(a, "c") != want {
			t.Errorf("c listed: %v, want %v", !want, want)
		}
	}
	load(false)
	f.add(t, "c")
	load(true)
	if err := f.adm.Deprovision(ctx, taddr("c")); err != nil {
		t.Fatal(err)
	}
	load(false)
}

// A load refused because a later one was installed is not a success when that one could not read every record.
func TestLoadDirectoryOlderThanAPartialLoadIsAnError(t *testing.T) {
	for _, older := range []string{"full", "newest"} {
		t.Run(older, func(t *testing.T) {
			f := newFixture(t, "a")
			a := f.client(t, "a")
			ctx := context.Background()
			if err := a.loadDirectory(ctx); err != nil {
				t.Fatal(err)
			}
			held := newHeldAt(t)
			t.Cleanup(func() { fetchRecordHook.Store(nil); rereadHook.Store(nil) })
			var out <-chan error
			failC := func(key string) error {
				if key == tkey("c") {
					return errors.New("no read")
				}
				return nil
			}
			if older == "full" {
				hook := held.pass // after the reads
				rereadHook.Store(&hook)
				out = held.start(t, func() error { return a.loadDirectory(ctx) })
				f.add(t, "c")
				fetchRecordHook.Store(&failC)
			} else {
				f.add(t, "c")
				st, err := a.directoryState(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var reads atomic.Int32
				hook := func(key string) error {
					if reads.Add(1) == 1 {
						held.pass() // the older load, after it read the message
						return nil
					}
					return failC(key)
				}
				fetchRecordHook.Store(&hook)
				out = held.start(t, func() error { return a.loadDirectoryNewest(ctx, st.LastSeq, true) })
			}
			var pe *partialLoadError
			if err := a.loadDirectory(ctx); !errors.As(err, &pe) {
				t.Fatalf("the later load: %v, want a partialLoadError", err)
			}
			fetchRecordHook.Store(nil)
			held.release()
			if err := <-out; err == nil {
				t.Error("the older load returned nil")
			}
			if err := a.loadDirectory(ctx); err != nil {
				t.Fatal(err)
			}
			if !listed(a, "c") {
				t.Error("the next load did not find c")
			}
		})
	}
}
