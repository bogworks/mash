package endpoint

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

func revRecord(user string) store.Record {
	return store.Record{Owner: "acme", Group: "team1", Instance: "bob", Agent: sap.AgentName, Account: "acme", User: user}
}

func setAfterFetchHook(t *testing.T, h func(key string)) {
	t.Helper()
	afterFetchRecordHook.Store(&h)
	t.Cleanup(func() { afterFetchRecordHook.Store(nil) })
}

// A directory poll installs a record's new key while reloadSender's read of the old one is in flight: the older
// result must not replace it.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadSenderDoesNotInstallOlderRecord(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	k1 := f.users["b"]
	k2 := newFormIdentity(t).User
	setAfterFetchHook(t, func(key string) {
		if key != tkey("b") {
			return
		}
		afterFetchRecordHook.Store(nil) // the reload below reads records too
		if _, err := f.adm.SetUser(context.Background(), taddr("b"), f.e.Account, k1, k2); err != nil {
			t.Error(err)
			return
		}
		if err := a.loadDirectory(context.Background()); err != nil {
			t.Error(err)
		}
	})
	a.reloadSender(sap.SenderHeader{V: 1, User: k1, Name: tkey("b")})
	a.mu.RLock()
	defer a.mu.RUnlock()
	if got := a.dir[tkey("b")].User; got != k2 {
		t.Errorf("the cache holds key %q for b after the older read, want the replaced-in key %q", got, k2)
	}
	if n, ok := a.byUser[k1]; ok {
		t.Errorf("the replaced key still names %q", n)
	}
}

func TestLearnDoesNotInstallOlderRecord(t *testing.T) {
	e := keyEndpoint(nil)
	e.learn(map[string]recordResult{lrName: {rec: revRecord("K2"), rev: 10}})
	e.learn(map[string]recordResult{lrName: {rec: revRecord("K1"), rev: 5}})
	if got := e.dir[lrName].User; got != "K2" {
		t.Errorf("learn installed an older record: key %q, want K2", got)
	}
	if n, ok := e.byUser["K1"]; ok {
		t.Errorf("the older key names %q", n)
	}
}

func TestInstallDirectoryDoesNotInstallOlderRecord(t *testing.T) {
	e := keyEndpoint(nil)
	e.installDirectory(map[string]recordResult{lrName: {rec: revRecord("K2"), rev: 10}})
	e.installDirectory(map[string]recordResult{lrName: {rec: revRecord("K1"), rev: 5}})
	if got := e.dir[lrName].User; got != "K2" {
		t.Errorf("installDirectory installed an older record: key %q, want K2", got)
	}
	if n, ok := e.byUser["K1"]; ok {
		t.Errorf("the older key names %q", n)
	}
}

var errGoneForTest = errors.New("deleted")

// A snapshot that lists a key as deleted, or does not list it, does not drop a record read after the snapshot saw the
// stream.
func TestInstallDirectoryKeepsRecordReadAfterTheSnapshot(t *testing.T) {
	e := keyEndpoint(nil)
	e.installDirectory(map[string]recordResult{
		"x": {rec: store.Record{Instance: "x", User: "UX"}, rev: 20},
		"y": {rec: store.Record{Instance: "y", User: "UY"}, rev: 20},
		"z": {rec: store.Record{Instance: "z", User: "UZ"}, rev: 5},
	})
	e.installDirectoryAt(map[string]recordResult{
		"x": {err: errGoneForTest, gone: true, rev: 12}, // a delete marker older than the cached record
	}, 15) // y is not listed, and was read at 20, after the listing; z was read at 5, before it
	if _, ok := e.dir["x"]; !ok {
		t.Error("x, read after the delete marker, was dropped")
	}
	if _, ok := e.dir["y"]; !ok {
		t.Error("y, read after the snapshot's listing, was dropped")
	}
	if _, ok := e.dir["z"]; ok {
		t.Error("z, absent from a snapshot that saw it, was kept")
	}
	if e.byUser["UX"] != "x" || e.byUser["UY"] != "y" {
		t.Errorf("byUser = %v", e.byUser)
	}
}

// A directory poll reads the delete of a key while reloadSender's read of the record it had is in flight: the older
// result must not bring the deleted record back.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadSenderDoesNotInstallDeletedRecord(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	k1 := f.users["b"]
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	setAfterFetchHook(t, func(key string) {
		if key != tkey("b") {
			return
		}
		afterFetchRecordHook.Store(nil) // the reload below reads records too
		if err := kv.Delete(context.Background(), tkey("b")); err != nil {
			t.Error(err)
			return
		}
		if err := a.loadDirectory(context.Background()); err != nil {
			t.Error(err)
		}
	})
	a.reloadSender(sap.SenderHeader{V: 1, User: k1, Name: tkey("b")})
	a.mu.RLock()
	_, inDir := a.dir[tkey("b")]
	named := a.byUser[k1]
	a.mu.RUnlock()
	if inDir {
		t.Error("the deleted record of b is in the cache after the older read")
	}
	if named != "" {
		t.Errorf("the deleted record's key still names %q", named)
	}
	for _, p := range a.Who() {
		if flatOf(p.Record) == tkey("b") {
			t.Error("b is listed by Who after it was deleted")
		}
	}
}

// A snapshot holds a delete marker for a key and a put read at a lower revision than the marker: the put is the older
// state and is not installed. A put read at a higher revision replaces the marker.
func TestInstallDirectoryDoesNotInstallPutOlderThanDeleteMarker(t *testing.T) {
	e := keyEndpoint(nil)
	e.installDirectory(map[string]recordResult{lrName: {err: errGoneForTest, gone: true, rev: 10}})
	if _, ok := e.dir[lrName]; ok {
		t.Fatal("a delete marker installed a record")
	}
	if got := e.dirRev[lrName]; got != 10 {
		t.Fatalf("the delete marker's revision is %d, want 10", got)
	}
	e.installDirectory(map[string]recordResult{lrName: {rec: revRecord("K1"), rev: 5}})
	if _, ok := e.dir[lrName]; ok {
		t.Error("a put older than the delete marker was installed")
	}
	if n, ok := e.byUser["K1"]; ok {
		t.Errorf("the older key names %q", n)
	}
	e.installDirectory(map[string]recordResult{lrName: {rec: revRecord("K2"), rev: 12}})
	if got := e.dir[lrName].User; got != "K2" {
		t.Errorf("a put newer than the delete marker: key %q, want K2", got)
	}
}
