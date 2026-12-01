package endpoint

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
)

// installAt installs a snapshot of a directory stream created at created whose last sequence is lastSeq.
func installAt(e *Endpoint, got map[string]recordResult, lastSeq uint64, created time.Time) {
	e.installDirectoryAt(got, lastSeq, created)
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
	installAt(e, map[string]recordResult{
		"b": {rec: store.Record{Instance: "b", User: "K2"}, rev: 5},
		"c": {rec: store.Record{Instance: "c", User: "KC"}, rev: 6},
	}, 10, created)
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
