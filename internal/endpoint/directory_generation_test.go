package endpoint

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// Case 1 (#2066): reloadSender reads a sender at a revision below the cached one. With the stream's creation time
// unchanged that is a record replaced while the read was in flight, and it is refused. With a creation time that is not
// the one the revisions were read from, the stream was recreated: the revisions held are the old stream's, and the
// sender's new key is installed.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadSenderAfterARecreateInstallsTheNewKey(t *testing.T) {
	f := newFixture(t, "a")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	f.add(t, "c")
	c := tkey("c")
	cur := f.record(t, c)
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := sap.SenderHeader{V: 1, User: cur.User, Name: c}

	a.mu.Lock() // the cache holds a revision of a stream that numbered higher, and the stream's creation time is the same
	a.dirCreated = st.Created
	a.dirRev = map[string]uint64{c: 1 << 40}
	a.mu.Unlock()
	if a.reloadSender(h) {
		t.Fatal("a lower revision with an unchanged creation time was installed")
	}
	a.mu.RLock()
	_, held := a.dir[c]
	a.mu.RUnlock()
	if held {
		t.Fatal("the refused read is in the directory")
	}

	a.mu.Lock() // now the cache was filled from another stream
	a.dirCreated = st.Created.Add(-time.Hour)
	epoch := a.dirEpoch
	delete(a.failedLookups, c+"\x00"+cur.User)
	a.mu.Unlock()
	if !a.reloadSender(h) {
		t.Fatal("after a recreate, the sender's new key was not installed")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.dir[c].User != cur.User {
		t.Errorf("c holds key %q, want %q", a.dir[c].User, cur.User)
	}
	if !a.dirCreated.Equal(st.Created) || a.dirEpoch != epoch+1 {
		t.Errorf("created %v, epoch %d: want the stream's %v and %d", a.dirCreated, a.dirEpoch, st.Created, epoch+1)
	}
}

// Case 2 (#2066): a load of the old stream that finishes after a load of the recreated one is dropped, and the new
// records stay.
func TestLoadOfTheOldStreamAfterTheRecreatedOneIsDropped(t *testing.T) {
	c1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c2 := c1.Add(24 * time.Hour)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_old"}, rev: 40}}, c1)
	e.mu.RLock()
	epoch := e.dirEpoch // both loads start here, on the old stream
	e.mu.RUnlock()

	newer := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_new"}, rev: 3}}
	e.freshRead = func(context.Context, string) recordResult { return newer["b"] } // the key the load reads again
	if _, err := e.installLoaded(context.Background(), newer, c2, DirState{Created: c2, LastSeq: 4}, &epoch); err != nil {
		t.Fatal(err)
	}
	older := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_old"}, rev: 40}}
	_, err := e.installLoaded(context.Background(), older, c1, DirState{Created: c1, LastSeq: 41}, &epoch)
	if !errors.Is(err, errDirectoryRetry) {
		t.Fatalf("the load of the old stream returned %v, want errDirectoryRetry", err)
	}
	if got := e.dir["b"].User; got != "K_new" || e.dirRev["b"] != 3 || !e.dirCreated.Equal(c2) {
		t.Errorf("b holds key %q at revision %d, created %v: want K_new at 3, %v", got, e.dirRev["b"], e.dirCreated, c2)
	}
	if e.byUser["K_new"] != "b" || len(e.byUser) != 1 {
		t.Errorf("byUser = %v", e.byUser)
	}
}

// Case 3 (#2066): a concurrent install during the read again at the same revision the load found refused (a revision a
// restore reused) is told from the cached one by the key's generation, and stays.
func TestRereadDoesNotOverwriteAnInstallAtAReusedRevision(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_new"}, rev: 40}}, created)
	h := func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.dir["b"] = store.Record{Instance: "b", User: "K_conc"}
		e.byUser["K_conc"] = "b"
		e.setDirRev("b", 40) // the same revision as the cached one
	}
	rereadHook.Store(&h)
	t.Cleanup(func() { rereadHook.Store(nil) })
	old := store.Record{Instance: "b", User: "K_old"}
	if _, err := loadAt(e, map[string]recordResult{"b": {rec: old, rev: 30}}, created,
		DirState{Created: created, LastSeq: 120}, map[string]recordResult{"b": {rec: old, rev: 30}}); err != nil {
		t.Fatal(err)
	}
	if got := e.dir["b"].User; got != "K_conc" {
		t.Errorf("b holds key %q, want K_conc (the concurrent install)", got)
	}
}

// A sender read that is in flight when another read finds the stream recreated may hold the old stream's record: it
// is not installed (codex High on #2565).
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadSenderInFlightDuringARecreateIsNotInstalled(t *testing.T) {
	f := newFixture(t, "a")
	a := f.client(t, "a")
	if err := a.loadDirectory(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.add(t, "c")
	c := tkey("c")
	cur := f.record(t, c)
	h := sap.SenderHeader{V: 1, User: cur.User, Name: c}
	hook := func(string) error {
		a.mu.Lock()
		a.dirEpoch++ // another read found the stream recreated while this one was in flight
		a.mu.Unlock()
		return nil
	}
	fetchRecordHook.Store(&hook)
	defer fetchRecordHook.Store(nil)
	if a.reloadSender(h) {
		t.Fatal("a read in flight during a recreate was installed")
	}
	a.mu.RLock()
	_, held := a.dir[c]
	a.mu.RUnlock()
	if held {
		t.Fatal("the in-flight read is in the directory")
	}
}

// A full load that removes a key moves its generation, so a load that read the key earlier and rereads it later does
// not put the deleted record back (codex High on #2565).
func TestFullLoadRemovingAKeyMovesItsGeneration(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_b"}, rev: 40}}, created)
	e.mu.RLock()
	gen := e.dirGen["b"]
	e.mu.RUnlock()
	installAt(e, map[string]recordResult{}, created) // a full load that no longer lists b
	e.mu.RLock()
	defer e.mu.RUnlock()
	if _, ok := e.dir["b"]; ok {
		t.Fatal("b is still in the directory")
	}
	if e.dirGen["b"] == gen {
		t.Errorf("b's generation did not move (%d): a reread that saw it earlier would restore it", gen)
	}
}

// A sender read that finds a recreated stream is read again before it is installed, since the first read may have
// come from the old stream (codex High on #2565). The record is changed between the two reads: the signer only the
// first read saw is refused, and the current one is installed by its own lookup.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadSenderReadsAgainAfterFindingARecreate(t *testing.T) {
	f := newFixture(t, "a")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	f.add(t, "c")
	c := tkey("c")
	cur := f.record(t, c)
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := sap.SenderHeader{V: 1, User: cur.User, Name: c}
	a.mu.Lock()
	a.dirCreated = st.Created.Add(-time.Hour)
	a.dirRev = map[string]uint64{c: 1 << 40}
	a.mu.Unlock()
	next := newFormIdentity(t).User
	calls := 0
	hook := func(string) error {
		if calls++; calls == 2 { // the first read saw cur.User; the record changes before the second one
			if _, err := f.adm.SetUser(ctx, taddr("c"), f.e.Account, cur.User, next); err != nil {
				t.Error(err)
			}
		}
		return nil
	}
	fetchRecordHook.Store(&hook)
	defer fetchRecordHook.Store(nil)
	if a.reloadSender(h) {
		t.Fatal("the obsolete signer of the first read was installed")
	}
	if calls != 2 {
		t.Errorf("the sender was read %d times, want 2 (once, then again after the recreate was found)", calls)
	}
	a.mu.RLock()
	_, held := a.dir[c]
	_, byOld := a.byUser[cur.User]
	a.mu.RUnlock()
	if held || byOld {
		t.Fatalf("the obsolete signer is in the directory (record %v, byUser %v)", held, byOld)
	}
	if !a.reloadSender(sap.SenderHeader{V: 1, User: next, Name: c}) {
		t.Fatal("the current signer was not installed after a recreate")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.dir[c].User != next {
		t.Errorf("c holds key %q, want %q", a.dir[c].User, next)
	}
}

// A full load that drops a key held only as a delete marker moves the key's generation too, so an earlier load's
// reread cannot restore the removed signer (codex High on #2565).
func TestFullLoadDroppingADeleteMarkerMovesItsGeneration(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {err: errors.New("deleted"), gone: true, rev: 40}}, created)
	e.mu.RLock()
	gen, held := e.dirGen["b"], e.dirRev["b"]
	e.mu.RUnlock()
	if held != 40 {
		t.Fatalf("the marker revision is %d, want 40", held)
	}
	installAt(e, map[string]recordResult{}, created)
	e.mu.RLock()
	defer e.mu.RUnlock()
	if _, ok := e.dirRev["b"]; ok || e.dirGen["b"] == gen {
		t.Errorf("marker kept (%v) or generation unchanged (%d)", e.dirRev["b"], e.dirGen["b"])
	}
}

// The one-message step does not install a reply when the stream was found recreated while it was in flight (codex High
// on #2565).
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestOneMessageStepInFlightDuringARecreateIsNotInstalled(t *testing.T) {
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
	hook := func(string) error {
		a.mu.Lock()
		a.dirEpoch++ // a sender read found the stream recreated while this step was in flight
		a.mu.Unlock()
		return nil
	}
	fetchRecordHook.Store(&hook)
	defer fetchRecordHook.Store(nil)
	if err := a.loadDirectoryNewest(ctx, st.LastSeq, true); err == nil {
		t.Fatal("the reply was installed after a recreate")
	}
	a.mu.RLock()
	_, held := a.dir[tkey("c")]
	a.mu.RUnlock()
	if held {
		t.Fatal("c is in the directory")
	}
}
