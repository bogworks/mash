package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// installAt installs a snapshot of a directory stream created at created, with the guard in force unless the stream
// was recreated.
func installAt(e *Endpoint, got map[string]recordResult, created time.Time) {
	e.installDirectoryAt(got, nil, created)
}

// loadAt is the end of loadDirectory: the records read, the creation time the listing saw, the confirm read st, and
// what the stream holds for each key now (fresh: what a read again of that key returns; a key not in it fails).
func loadAt(e *Endpoint, got map[string]recordResult, listed time.Time, st DirState, fresh map[string]recordResult) (int, error) {
	e.freshRead = func(_ context.Context, key string) recordResult {
		if r, ok := fresh[key]; ok {
			return r
		}
		return recordResult{err: errors.New("read failed")}
	}
	return e.installLoaded(context.Background(), got, listed, st)
}

// A restore keeps Created and lowers the stream's sequence. The cached record of b is the newer, lost one (revision 40);
// the stream holds the restored one at 30. The confirm read's last sequence (120) is above every cached revision, and
// the writes made after the restore may have lifted it past anything seen before: the sequence tells nothing. b was read
// at 30 below the cached 40, is read again, and the fresh read (K_old at 30) is installed even though it is lower.
func TestLoadRestoreInstallsTheFreshReadOfARefusedKey(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, lastSeq := range []uint64{60, 120} {
		e := keyEndpoint(nil)
		installAt(e, map[string]recordResult{
			"b": {rec: store.Record{Instance: "b", User: "K_new"}, rev: 40},
			"c": {rec: store.Record{Instance: "c", User: "KC"}, rev: 50},
		}, created)
		old := store.Record{Instance: "b", User: "K_old"}
		snap := map[string]recordResult{
			"b": {rec: old, rev: 30},
			"c": {rec: store.Record{Instance: "c", User: "KC"}, rev: 31},
		}
		st := DirState{Created: created, LastSeq: lastSeq}
		failed, err := loadAt(e, snap, created, st, map[string]recordResult{"b": {rec: old, rev: 30}, "c": snap["c"]})
		if err != nil || failed != 0 {
			t.Fatalf("last seq %d: failed %d, err %v", lastSeq, failed, err)
		}
		if got := e.dir["b"].User; got != "K_old" || e.dirRev["b"] != 30 {
			t.Errorf("last seq %d: b holds key %q at revision %d, want K_old at 30 (the stream is the truth)", lastSeq, got, e.dirRev["b"])
		}
		if _, ok := e.byUser["K_new"]; ok {
			t.Errorf("last seq %d: the lost key of b still names an endpoint", lastSeq)
		}
		if e.byUser["K_old"] != "b" {
			t.Errorf("last seq %d: byUser = %v", lastSeq, e.byUser)
		}
	}
}

// A stale read in flight (#1759): the load read b at revision 10 while a newer record (11) was installed. The read
// again returns 11, the newer record, which stays.
func TestLoadStaleReadInFlightKeepsTheNewerRecord(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K11"}, rev: 11}}, created)
	snap := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K10"}, rev: 10}}
	fresh := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K11"}, rev: 11}}
	if _, err := loadAt(e, snap, created, DirState{Created: created, LastSeq: 12}, fresh); err != nil {
		t.Fatal(err)
	}
	if got := e.dir["b"].User; got != "K11" || e.dirRev["b"] != 11 {
		t.Errorf("b holds key %q at revision %d, want K11 at 11", got, e.dirRev["b"])
	}
	if _, ok := e.byUser["K10"]; ok {
		t.Error("the older key names an endpoint")
	}
}

// H2: a concurrent read installs a newer record of b after the load read it again and before the load installs. The
// fresh read is installed only while the revision held is the one the load found refused, so the concurrent record stays.
func TestLoadConcurrentReadAfterTheRereadStays(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_new"}, rev: 40}}, created)
	h := func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.dir["b"] = store.Record{Instance: "b", User: "K_conc"}
		e.byUser["K_conc"] = "b"
		e.setDirRev("b", 50)
	}
	rereadHook.Store(&h)
	t.Cleanup(func() { rereadHook.Store(nil) })
	old := store.Record{Instance: "b", User: "K_old"}
	if _, err := loadAt(e, map[string]recordResult{"b": {rec: old, rev: 30}}, created,
		DirState{Created: created, LastSeq: 120}, map[string]recordResult{"b": {rec: old, rev: 30}}); err != nil {
		t.Fatal(err)
	}
	if got := e.dir["b"].User; got != "K_conc" || e.dirRev["b"] != 50 {
		t.Errorf("b holds key %q at revision %d, want K_conc at 50 (the concurrent record)", got, e.dirRev["b"])
	}
	if e.byUser["K_conc"] != "b" {
		t.Errorf("byUser = %v", e.byUser)
	}
}

// A read again that fails is a failed read: the cached record is kept and the load counts it.
func TestLoadFailedRereadKeepsTheCachedRecord(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_new"}, rev: 40}}, created)
	snap := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_old"}, rev: 30}}
	failed, err := loadAt(e, snap, created, DirState{Created: created, LastSeq: 120}, nil) // no fresh read: it fails
	if err != nil {
		t.Fatal(err)
	}
	if failed != 1 {
		t.Errorf("failed = %d, want 1", failed)
	}
	if got := e.dir["b"].User; got != "K_new" || e.dirRev["b"] != 40 {
		t.Errorf("b holds key %q at revision %d, want K_new at 40", got, e.dirRev["b"])
	}
}

// A key the stream no longer holds when it is read again is dropped, at the marker's revision if it has one.
func TestLoadRereadFindsTheKeyGone(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_new"}, rev: 40}}, created)
	snap := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_old"}, rev: 30}}
	fresh := map[string]recordResult{"b": {err: errors.New("deleted"), gone: true, rev: 31}}
	if _, err := loadAt(e, snap, created, DirState{Created: created, LastSeq: 120}, fresh); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.dir["b"]; ok {
		t.Error("b is still in the cache")
	}
	if e.dirRev["b"] != 31 {
		t.Errorf("dirRev[b] = %d, want the marker's 31", e.dirRev["b"])
	}
}

// The stream was recreated between the listing and the confirm read: the records belong to a stream the listing did
// not see, so nothing is installed.
func TestInstallLoadedRefusesAStreamRecreatedDuringTheLoad(t *testing.T) {
	c1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 8}}, c1)
	got := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K2"}, rev: 2}}
	_, err := e.installLoaded(context.Background(), got, c1, DirState{Created: c1.Add(time.Hour), LastSeq: 3})
	if err == nil {
		t.Fatal("a load across a recreate was installed")
	}
	if e.dir["b"].User != "K1" || e.dirRev["b"] != 8 {
		t.Errorf("the cache changed: b %q at %d", e.dir["b"].User, e.dirRev["b"])
	}
}

// A different created time means a new stream: the cached revisions mean nothing, even when they are comparable.
func TestInstallDirectoryResetsWhenTheStreamIsRecreated(t *testing.T) {
	c1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c2 := c1.Add(time.Hour)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 8}}, c1)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K2"}, rev: 3}}, c2)
	if got := e.dir["b"].User; got != "K2" {
		t.Errorf("b holds key %q after the stream was recreated, want K2", got)
	}
	// the same stream again: the guard is back in force
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 2}}, c2)
	if got := e.dir["b"].User; got != "K2" {
		t.Errorf("b holds key %q, want K2: an older read of the same stream is refused", got)
	}
}

// The directory bucket is deleted and made again while an endpoint holds its records: the replaced key of b, at a low
// sequence of the new stream, must be the one trusted, and a sender removed in the new bucket must be gone.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestDirectoryRecreatedBucketIsNotShadowedByTheOldRevisions(t *testing.T) {
	f := newFixture(t, "a", "b", "c")
	ctx := context.Background()
	a := f.client(t, "a")
	k1 := f.users["b"]
	for i := 0; i < 4; i++ { // directory writes, so the revision of b is well above 1
		next := newFormIdentity(t).User
		if _, err := f.adm.SetUser(ctx, taddr("b"), f.e.Account, k1, next); err != nil {
			t.Fatal(err)
		}
		k1 = next
	}
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	a.mu.RLock()
	rev, held := a.dirRev[tkey("b")], a.dir[tkey("b")].User
	a.mu.RUnlock()
	if rev < 5 || held != k1 {
		t.Fatalf("before the recreate: b at revision %d with key %q, want a revision of 5 or more and %q", rev, held, k1)
	}
	recA := f.record(t, tkey("a"))
	recB := f.record(t, tkey("b"))

	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	if err := js.DeleteKeyValue(ctx, store.DirectoryBucket); err != nil {
		t.Fatal(err)
	}
	if err := f.adm.Init(ctx); err != nil {
		t.Fatal(err)
	}
	kv, err := testenv.Directory(ctx, js)
	if err != nil {
		t.Fatal(err)
	}
	k2 := newFormIdentity(t).User
	recB.User = k2
	for k, r := range map[string]store.Record{tkey("a"): recA, tkey("b"): recB} { // c is not written: removed
		v, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := kv.Put(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if got := a.dir[tkey("b")].User; got != k2 {
		t.Errorf("the cache holds key %q for b, want the key %q written in the recreated bucket", got, k2)
	}
	if n, ok := a.byUser[k1]; ok {
		t.Errorf("the old key of b still names %q", n)
	}
	if _, ok := a.dir[tkey("c")]; ok {
		t.Error("c, removed in the recreated bucket, is still in the cache")
	}
}

// The bucket is recreated after the listing and before the records are read: the load installs nothing and says so,
// and the next load takes the new stream's records.
func TestDirectoryLoadAcrossARecreateInstallsNothing(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	a := f.client(t, "a")
	k1 := f.users["b"]
	for i := 0; i < 4; i++ {
		next := newFormIdentity(t).User
		if _, err := f.adm.SetUser(ctx, taddr("b"), f.e.Account, k1, next); err != nil {
			t.Fatal(err)
		}
		k1 = next
	}
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	recA := f.record(t, tkey("a"))
	recB := f.record(t, tkey("b"))
	k2 := newFormIdentity(t).User
	recB.User = k2

	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	setFetchHook(t, func(string) error {
		once.Do(func() {
			if err := js.DeleteKeyValue(ctx, store.DirectoryBucket); err != nil {
				t.Error(err)
				return
			}
			if err := f.adm.Init(ctx); err != nil {
				t.Error(err)
				return
			}
			kv, err := testenv.Directory(ctx, js)
			if err != nil {
				t.Error(err)
				return
			}
			for k, r := range map[string]store.Record{tkey("a"): recA, tkey("b"): recB} {
				v, _ := json.Marshal(r)
				if _, err := kv.Put(ctx, k, v); err != nil {
					t.Error(err)
				}
			}
		})
		return nil
	})
	if err := a.loadDirectory(ctx); err == nil {
		t.Fatal("a load across a recreate reported success")
	}
	a.mu.RLock()
	held := a.dir[tkey("b")].User
	a.mu.RUnlock()
	if held != k1 {
		t.Errorf("the cache holds key %q for b after the refused load, want the old %q", held, k1)
	}
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if got := a.dir[tkey("b")].User; got != k2 {
		t.Errorf("the next load holds key %q for b, want %q", got, k2)
	}
}
