package endpoint

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// A full load that finds the stream recreated, with a record installed after its read again, installs nothing and
// changes nothing, since it cannot tell which stream that record is from. The next poll decides (#2565).
func TestRecreatingLoadWithAnInstallMadeAfterTheRereadInstallsNothing(t *testing.T) {
	c1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c2 := c1.Add(time.Hour)
	e := keyEndpoint(nil)
	installAt(e, map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_old"}, rev: 40}}, c1)
	h := func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.dir["b"] = store.Record{Instance: "b", User: "K_conc"}
		e.byUser = map[string]string{"K_conc": "b"}
		e.setDirRev("b", 5)
	}
	rereadHook.Store(&h)
	t.Cleanup(func() { rereadHook.Store(nil) })
	read := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_read"}, rev: 3}}
	e.freshRead = func(context.Context, string) recordResult { return read["b"] }
	st := DirState{Created: c2, Msgs: 1, LastSeq: 5}
	p := NewDirPoller(nil, nil)
	poll := func() error {
		_, err := p.Tick(context.Background(), func(context.Context) (DirState, error) { return st, nil },
			func(ctx context.Context) error {
				e.mu.RLock()
				epoch := e.dirEpoch
				e.mu.RUnlock()
				_, err := e.installLoaded(ctx, read, c2, st, &epoch)
				return err
			})
		return err
	}
	e.mu.RLock()
	epoch := e.dirEpoch
	e.mu.RUnlock()

	if err := poll(); !errors.Is(err, errDirectoryRetry) {
		t.Fatalf("the load returned %v, want errDirectoryRetry", err)
	}
	if got := e.dir["b"].User; got != "K_conc" || e.dirRev["b"] != 5 || !e.dirCreated.Equal(c1) || e.dirEpoch != epoch {
		t.Errorf("b holds key %q at revision %d, created %v, epoch %d: want K_conc at 5, %v, %d (nothing changed)",
			got, e.dirRev["b"], e.dirCreated, e.dirEpoch, c1, epoch)
	}
	rereadHook.Store(nil) // no more installs in flight
	if err := poll(); err != nil {
		t.Fatalf("the next poll: %v", err)
	}
	if got := e.dir["b"].User; got != "K_read" || e.dirRev["b"] != 3 || !e.dirCreated.Equal(c2) || e.dirEpoch != epoch+1 {
		t.Errorf("after the next poll b holds key %q at revision %d, created %v, epoch %d: want K_read at 3, %v, %d",
			got, e.dirRev["b"], e.dirCreated, e.dirEpoch, c2, epoch+1)
	}
	if e.byUser["K_read"] != "b" || len(e.byUser) != 1 {
		t.Errorf("byUser = %v", e.byUser)
	}
}

// The first creation time set moves the epoch too: a load that started before it, of a stream since replaced, is
// dropped. The load that sets it is not stale to itself (#2565).
func TestLoadStartedBeforeTheFirstCreationTimeIsDropped(t *testing.T) {
	c1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c2 := c1.Add(time.Hour)
	e := keyEndpoint(nil)
	epoch := e.dirEpoch // both loads start here, before any creation time is known
	newer := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_new"}, rev: 3}}
	if _, err := e.installLoaded(context.Background(), newer, c2, DirState{Created: c2, LastSeq: 3}, &epoch); err != nil {
		t.Fatalf("the first load: %v", err)
	}
	older := map[string]recordResult{"b": {rec: store.Record{Instance: "b", User: "K_old"}, rev: 40}}
	_, err := e.installLoaded(context.Background(), older, c1, DirState{Created: c1, LastSeq: 40}, &epoch)
	if !errors.Is(err, errDirectoryRetry) {
		t.Fatalf("the load of the old stream returned %v, want errDirectoryRetry", err)
	}
	if got := e.dir["b"].User; got != "K_new" || !e.dirCreated.Equal(c2) {
		t.Errorf("b holds key %q, created %v: want K_new, %v", got, e.dirCreated, c2)
	}
}

// A sender read that fails, or reads another key, while a recreate is found elsewhere says nothing about the current
// stream: it is not remembered as a failed lookup, and the sender is read again (#2565).
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestReloadSenderDoesNotRememberAReadAcrossARecreate(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		name := "the read failed"
		if mismatch {
			name = "the read saw another key"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "a")
			a := f.client(t, "a")
			ctx := context.Background()
			if err := a.loadDirectory(ctx); err != nil {
				t.Fatal(err)
			}
			f.add(t, "c")
			c := tkey("c")
			cur := f.record(t, c)
			want := cur.User
			if mismatch {
				want = newFormIdentity(t).User
			}
			calls := 0
			setFetchHook(t, func(string) error {
				switch calls++; calls {
				case 1:
					a.mu.Lock()
					a.dirEpoch++ // another read found the stream recreated while this one is in flight
					a.mu.Unlock()
					if !mismatch {
						return errors.New("transient")
					}
				case 2:
					if mismatch { // the current stream holds the sender's key
						if _, err := f.adm.SetUser(ctx, taddr("c"), f.e.Account, cur.User, want); err != nil {
							t.Error(err)
						}
					}
				}
				return nil
			})
			if !a.reloadSender(sap.SenderHeader{V: 1, User: want, Name: c}) {
				t.Errorf("the sender was not installed (%d reads)", calls)
			}
			a.mu.RLock()
			defer a.mu.RUnlock()
			if len(a.failedLookups) != 0 {
				t.Errorf("failedLookups = %v, want none", a.failedLookups)
			}
		})
	}
}

// A record read on an open client while the stream was found recreated may be the old stream's: it is not installed,
// and is read again, so the endpoint is not reported missing (#2565).
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestRecordsReadAcrossARecreateAreReadAgain(t *testing.T) {
	callers := map[string]func(*testing.T, *Endpoint, string){
		"ensureRecord": func(_ *testing.T, a *Endpoint, c string) { a.ensureRecord(context.Background(), c) },
		"loadSenders": func(t *testing.T, a *Endpoint, c string) {
			hdr, subj, data := signedHeader(t, newFormIdentity(t), c)
			a.mu.Lock()
			a.fullDir = false
			a.mu.Unlock()
			raw := &jetstream.RawStreamMsg{Subject: subj, Header: hdr, Data: data}
			if err := a.loadSenders(context.Background(), []*jetstream.RawStreamMsg{raw}); err != nil {
				t.Error(err)
			}
		},
	}
	for name, call := range callers {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "a")
			a := f.client(t, "a")
			ctx := context.Background()
			f.add(t, "c")
			c := tkey("c")
			cur := f.record(t, c)
			next := newFormIdentity(t).User
			calls := 0
			setAfterFetchHook(t, func(string) {
				if calls++; calls != 1 {
					return
				}
				// the first read is made; the record changes and a recreate is found before it is installed
				if _, err := f.adm.SetUser(ctx, taddr("c"), f.e.Account, cur.User, next); err != nil {
					t.Error(err)
				}
				a.mu.Lock()
				a.dirEpoch++
				a.mu.Unlock()
			})
			call(t, a, c)
			a.mu.RLock()
			defer a.mu.RUnlock()
			if got := a.dir[c].User; got != next {
				t.Errorf("c holds key %q, want %q (read again)", got, next)
			}
			if _, ok := a.byUser[cur.User]; ok {
				t.Error("the key of the dropped read is in byUser")
			}
		})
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
