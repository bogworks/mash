package endpoint

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
)

// installAt installs a snapshot of a directory stream created at created whose last sequence is lastSeq.
func installAt(e *Endpoint, got map[string]recordResult, lastSeq uint64, created time.Time) error {
	_, err := e.installDirectoryAt(got, lastSeq, created)
	return err
}

// The directory stream is recreated (or restored from a backup) and its sequences start again from a low number: a
// cached record at a higher revision is the old stream's, and the guard must not keep it.
func TestInstallDirectoryResetsWhenTheSequenceGoesBack(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{
		"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 50},
		"c": {err: errGoneForTest, gone: true, rev: 60}, // a delete marker
	}, 60, created)
	if e.dirRev["b"] != 50 || e.dirRev["c"] != 60 {
		t.Fatalf("dirRev = %v", e.dirRev)
	}
	snap := func() map[string]recordResult {
		return map[string]recordResult{
			"b": {rec: store.Record{Instance: "b", User: "K2"}, rev: 5},
			"c": {rec: store.Record{Instance: "c", User: "KC"}, rev: 6},
		}
	}
	// the first load that sees the sequence below a held revision is not installed: a write after the confirm read
	// looks the same
	if err := installAt(e, snap(), 10, created); err == nil {
		t.Fatal("the first load with the sequence below the cached revisions was installed")
	}
	if e.dir["b"].User != "K1" || e.dirRev["b"] != 50 || e.dirRev["c"] != 60 {
		t.Fatalf("the first load changed the cache: dir b %q, dirRev %v", e.dir["b"].User, e.dirRev)
	}
	// the second still sees it: a rollback
	if err := installAt(e, snap(), 10, created); err != nil {
		t.Fatal(err)
	}
	if got := e.dir["b"].User; got != "K2" {
		t.Errorf("b holds key %q after the sequence went back, want K2", got)
	}
	if _, ok := e.byUser["K1"]; ok {
		t.Error("the old key of b still names an endpoint")
	}
	if got := e.dir["c"].User; got != "KC" {
		t.Errorf("c holds key %q, want KC (its marker was the old stream's)", got)
	}
	if e.dirRev["b"] != 5 || e.dirRev["c"] != 6 {
		t.Errorf("dirRev = %v, want the new revisions", e.dirRev)
	}
	if e.dirSeqBack {
		t.Error("dirSeqBack is still set after the reset")
	}
}

// A record read after the listing (a newer revision than the listing's last sequence) is not a reset: the confirm
// read sees the sequence, and the snapshot's older record does not replace the newer one.
func TestInstallDirectoryKeepsARecordReadAfterTheListing(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K0"}, rev: 5}}, 10, created)
	// reloadSender installed K2 at revision 12 while the snapshot (listed at 10) was fetching K1 at 10
	e.mu.Lock()
	e.dir["b"] = store.Record{Instance: "b", User: "K2"}
	e.byUser["K2"] = "b"
	e.dirRev["b"] = 12
	e.mu.Unlock()
	old := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 10}}
	if err := installAt(e, old, 12, created); err != nil { // the confirm read saw 12
		t.Fatal(err)
	}
	if got := e.dir["b"].User; got != "K2" || e.dirRev["b"] != 12 {
		t.Errorf("b holds key %q at revision %d, want K2 at 12", got, e.dirRev["b"])
	}
	// the confirm read was made before that write landed: not installed now, installed with the guard on the next load
	e.mu.Lock()
	e.dirRev["b"] = 13
	e.mu.Unlock()
	if err := installAt(e, old, 12, created); err == nil {
		t.Fatal("a load whose confirm read is below a cached revision was installed")
	}
	if got := e.dir["b"].User; got != "K2" {
		t.Errorf("b holds key %q after the refused load, want K2", got)
	}
	if err := installAt(e, old, 13, created); err != nil {
		t.Fatal(err)
	}
	if got := e.dir["b"].User; got != "K2" || e.dirRev["b"] != 13 {
		t.Errorf("b holds key %q at revision %d after the second load, want K2 at 13", got, e.dirRev["b"])
	}
	if e.dirSeqBack {
		t.Error("dirSeqBack is still set")
	}
}

// The stream was recreated between the listing and the confirm read: the records belong to a stream the listing did
// not see, so nothing is installed.
func TestInstallLoadedRefusesAStreamRecreatedDuringTheLoad(t *testing.T) {
	c1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 8}}, 9, c1)
	got := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K2"}, rev: 2}}
	_, err := e.installLoaded(got, c1, DirState{Created: c1.Add(time.Hour), LastSeq: 3})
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
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 8}}, 9, c1)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K2"}, rev: 3}}, 20, c2)
	if got := e.dir["b"].User; got != "K2" {
		t.Errorf("b holds key %q after the stream was recreated, want K2", got)
	}
	// the same stream again: the guard is back in force
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 2}}, 21, c2)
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
	kv, err := js.KeyValue(ctx, store.DirectoryBucket)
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
			kv, err := js.KeyValue(ctx, store.DirectoryBucket)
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
