package endpoint

import (
	"context"
	"testing"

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
