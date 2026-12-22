package endpoint

import (
	"context"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// A full load that finds the stream recreated keeps a record installed after its read again, at that record's revision
// (codex H1 round 4 on #2565).
func TestRecreatingLoadKeepsAnInstallMadeAfterTheReread(t *testing.T) {
	c1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c2 := c1.Add(time.Hour)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_old"}, rev: 40}}, c1)
	h := func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.dir["b"] = store.Record{Instance: "b", User: "K_conc"}
		e.byUser["K_conc"] = "b"
		e.setDirRev("b", 5)
	}
	rereadHook.Store(&h)
	t.Cleanup(func() { rereadHook.Store(nil) })
	read := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_read"}, rev: 3}}
	if _, err := loadAt(e, read, c2, DirState{Created: c2, LastSeq: 5}, read); err != nil {
		t.Fatal(err)
	}
	if got := e.dir["b"].User; got != "K_conc" || e.dirRev["b"] != 5 {
		t.Errorf("b holds key %q at revision %d, want K_conc at 5 (the concurrent record)", got, e.dirRev["b"])
	}
	if e.byUser["K_conc"] != "b" || len(e.byUser) != 1 {
		t.Errorf("byUser = %v", e.byUser)
	}
}

// A signer installed by another lookup while reloadSender asks for the stream's state and reads again is not replaced
// by that read (codex H2 round 4 on #2565).
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadSenderDoesNotReplaceASignerInstalledDuringItsSecondRead(t *testing.T) {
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
	a.mu.Lock() // the cache was filled from another stream, which numbered higher
	a.dirCreated = st.Created.Add(-time.Hour)
	a.dirRev = map[string]uint64{c: 1 << 40}
	a.mu.Unlock()
	calls := 0
	hook := func(string) error {
		if calls++; calls == 2 { // e.mu is free: another lookup installs a newer signer
			a.mu.Lock()
			defer a.mu.Unlock()
			a.dir[c] = store.Record{User: "K_newer"}
			a.byUser["K_newer"] = c
			a.setDirRev(c, 1<<41)
		}
		return nil
	}
	fetchRecordHook.Store(&hook)
	defer fetchRecordHook.Store(nil)
	if a.reloadSender(sap.SenderHeader{V: 1, User: cur.User, Name: c}) {
		t.Fatal("the superseded signer was installed")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if got := a.dir[c].User; got != "K_newer" {
		t.Errorf("c holds key %q, want K_newer", got)
	}
}

// A sender lookup overtaken by a recreate found elsewhere does not label valid mail unknown-signer, whether the other
// read installed the sender or not (codex H3 round 4 on #2565).
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestClassifyAfterARecreateFoundDuringTheLookup(t *testing.T) {
	for name, installs := range map[string]bool{"the other read installed the sender": true, "it did not": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "a")
			a := f.client(t, "a")
			ctx := context.Background()
			if err := a.loadDirectory(ctx); err != nil {
				t.Fatal(err)
			}
			id, c := newFormIdentity(t), tkey("c")
			if _, err := f.adm.Provision(ctx, taddr("c"), id.User, f.e.Account, "", admin.Meta{}); err != nil {
				t.Fatal(err)
			}
			rec := f.record(t, c)
			calls := 0
			hook := func(string) error {
				if calls++; calls == 1 { // a full load finds the stream recreated while this read is in flight
					a.mu.Lock()
					defer a.mu.Unlock()
					a.dirEpoch++
					if installs {
						a.dir[c] = rec
						a.byUser[rec.User] = c
						a.setDirRev(c, 1)
					}
				}
				return nil
			}
			fetchRecordHook.Store(&hook)
			defer fetchRecordHook.Store(nil)
			hdr, subj, data := signedHeader(t, id, c)
			from, trust, _, ok := a.classify(subj, hdr.Values(sap.HeaderName), data, time.Now())
			if !ok || trust != sap.TrustVerified || from != c {
				t.Errorf("got (%q,%s,%v), want (%q,%s)", from, trust, ok, c, sap.TrustVerified)
			}
		})
	}
}
