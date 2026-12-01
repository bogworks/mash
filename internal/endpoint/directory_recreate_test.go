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

// installAt installs a snapshot of a directory stream created at created whose last sequence is lastSeq, with the guard
// in force unless the stream was recreated.
func installAt(e *Endpoint, got map[string]recordResult, lastSeq uint64, created time.Time) error {
	e.installDirectoryAt(got, lastSeq, created, false)
	return nil
}

// loadAt is the end of loadDirectory: the records read, the creation time the listing saw, the confirm read st, and
// the one more state read st2 that a sequence below dirHigh asks for.
func loadAt(e *Endpoint, got map[string]recordResult, listed time.Time, st, st2 DirState) error {
	_, err := e.installLoaded(got, listed, st, func() (DirState, error) { return st2, nil })
	return err
}

// A restore keeps Created and lowers the stream's last sequence, but not below every cached revision: the old record
// of b is at revision 30, the cached (newer, lost) one at 40. The state read sees 60 below the 100 known to exist, the
// second read agrees, and the snapshot is installed as read in this poll with the guard reset.
func TestLoadRollbackAboveEveryCachedRevisionResetsInThePoll(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{
		"b": {rec: store.Record{Instance: "b", User: "K_new"}, rev: 40},
		"c": {rec: store.Record{Instance: "c", User: "KC"}, rev: 50},
	}, 100, created)
	if e.dirHigh != 100 {
		t.Fatalf("dirHigh = %d, want 100", e.dirHigh)
	}
	snap := map[string]recordResult{
		"b": {rec: store.Record{Instance: "b", User: "K_old"}, rev: 30},
		"c": {rec: store.Record{Instance: "c", User: "KC"}, rev: 31},
	}
	restored := DirState{Created: created, LastSeq: 60}
	if err := loadAt(e, snap, created, restored, restored); err != nil {
		t.Fatalf("a rollback was not installed in the poll: %v", err)
	}
	if got := e.dir["b"].User; got != "K_old" {
		t.Errorf("b holds key %q after the rollback, want K_old (the stream is the truth)", got)
	}
	if _, ok := e.byUser["K_new"]; ok {
		t.Error("the lost key of b still names an endpoint")
	}
	if e.dirRev["b"] != 30 || e.dirRev["c"] != 31 {
		t.Errorf("dirRev = %v, want the restored revisions", e.dirRev)
	}
	if e.dirHigh != 60 {
		t.Errorf("dirHigh = %d, want 60", e.dirHigh)
	}
}

// A write that landed after the confirm read: the first state read is below dirHigh, the second is not, so the guard
// stays, the newer cached key is kept, and the load installs in the same poll.
func TestLoadWriteAfterTheConfirmReadKeepsTheGuard(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K0"}, rev: 5}}, 10, created)
	// reloadSender installed K2 at revision 12 while the snapshot (listed at 10) was fetching K1 at 10
	e.mu.Lock()
	e.dir["b"] = store.Record{Instance: "b", User: "K2"}
	e.byUser["K2"] = "b"
	e.setDirRev("b", 12)
	e.mu.Unlock()
	if e.dirHigh != 12 {
		t.Fatalf("dirHigh = %d, want 12", e.dirHigh)
	}
	old := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 10}}
	if err := loadAt(e, old, created, DirState{Created: created, LastSeq: 10}, DirState{Created: created, LastSeq: 12}); err != nil {
		t.Fatal(err)
	}
	if got := e.dir["b"].User; got != "K2" || e.dirRev["b"] != 12 {
		t.Errorf("b holds key %q at revision %d, want K2 at 12", got, e.dirRev["b"])
	}
	if e.dirHigh != 12 {
		t.Errorf("dirHigh = %d, want 12", e.dirHigh)
	}
}

// The stream was recreated between the first and the second state read: nothing is installed.
func TestLoadRecreatedBetweenTheStateReadsInstallsNothing(t *testing.T) {
	c1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 8}}, 9, c1)
	got := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K2"}, rev: 2}}
	err := loadAt(e, got, c1, DirState{Created: c1, LastSeq: 3}, DirState{Created: c1.Add(time.Hour), LastSeq: 3})
	if err == nil {
		t.Fatal("a load across a recreate was installed")
	}
	if e.dir["b"].User != "K1" || e.dirRev["b"] != 8 {
		t.Errorf("the cache changed: b %q at %d", e.dir["b"].User, e.dirRev["b"])
	}
}

// The stream was recreated between the listing and the confirm read: the records belong to a stream the listing did
// not see, so nothing is installed.
func TestInstallLoadedRefusesAStreamRecreatedDuringTheLoad(t *testing.T) {
	c1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K1"}, rev: 8}}, 9, c1)
	got := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K2"}, rev: 2}}
	_, err := e.installLoaded(got, c1, DirState{Created: c1.Add(time.Hour), LastSeq: 3}, nil)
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
