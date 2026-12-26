package admin_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
)

// The server stores an entry under a name that no endpoint can have. The lists give it as a damaged one, beside the others.
func TestDirectoryEntryWithAnOddName(t *testing.T) {
	e, a, js := setup(t)
	ctx := context.Background()
	good := ep(t, "good")
	_, user := e.Mint(t, good)
	if _, err := a.Provision(ctx, good, user, e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(ctx, "$KV."+store.DirectoryBucket+".a~b", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	const why = "not the name of an endpoint; it does no harm: leave it"
	recs, bad, err := a.List(ctx)
	if err != nil || len(recs) != 1 || len(bad) != 1 || bad[0].Key != "a~b" || bad[0].Error != why {
		t.Errorf("List: %+v, bad %+v, %v", recs, bad, err)
	}
	snap, err := a.Audit(ctx)
	if err != nil || len(snap.Records) != 1 || len(snap.BadRecords) != 1 || snap.BadRecords[0].Key != "a~b" || snap.BadRecords[0].Error != why {
		t.Errorf("Audit: %+v, bad %+v, %v", snap.Records, snap.BadRecords, err)
	}
	stored, err := a.StoredRecords(ctx)
	if err != nil || len(stored) != 2 || stored[0].Key != "a~b" || stored[0].Err == nil || stored[0].Signed || stored[1].Err != nil {
		t.Errorf("StoredRecords: %+v %v", stored, err)
	}
}

// Every function that uses the value of a directory entry treats one that is no record as damaged: it takes nothing
// from it, changes nothing, and says so.
func TestDamagedDirectoryEntry(t *testing.T) {
	e, a, js := setup(t)
	ctx := context.Background()
	kv, err := js.KeyValue(ctx, store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	good := ep(t, "good")
	_, goodUser := e.Mint(t, good)
	if _, err := a.Provision(ctx, good, goodUser, e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		hdr  nats.Header
		val  func(rec []byte) []byte
	}{
		{"header", nats.Header{"Nats-Stream": {"s"}, "Nats-Subject": {"s"}, "Nats-Sequence": {"next"}, "Nats-Time-Stamp": {"2026-01-01T00:00:00Z"}}, func(b []byte) []byte { return b }},
		{"marker", nats.Header{"Nats-Stream": {"s"}, "KV-Operation": {"DEL"}}, func([]byte) []byte { return nil }},
		{"status", nats.Header{"Status": {"404"}}, func([]byte) []byte { return nil }},
		{"junk", nil, func([]byte) []byte { return []byte(`{"error":"no"}`) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			ad := ep(t, c.name)
			_, user := e.Mint(t, ad)
			if _, err := a.Provision(ctx, ad, user, e.Account, "", admin.Meta{}); err != nil {
				t.Fatal(err)
			}
			was, err := kv.Get(ctx, ad.Flat())
			if err != nil {
				t.Fatal(err)
			}
			if c.hdr["Nats-Sequence"] != nil { // the revision a KV client would then write over
				c.hdr["Nats-Sequence"] = []string{strconv.FormatUint(was.Revision()+1, 10)}
			}
			ack, err := js.PublishMsg(ctx, &nats.Msg{Subject: "$KV." + store.DirectoryBucket + "." + ad.Flat(), Header: c.hdr, Data: c.val(was.Value())})
			if err != nil {
				t.Fatal(err)
			}
			damaged := func(what string, err error) {
				t.Helper()
				if !errors.Is(err, admin.ErrDamaged) {
					t.Errorf("%s: %v, want ErrDamaged", what, err)
				}
			}
			role := "r"
			_, err = a.SetMeta(ctx, ad, admin.MetaUpdate{Role: &role})
			damaged("SetMeta", err)
			_, _, err = a.UserOf(ctx, ad)
			damaged("UserOf", err)
			_, other := e.Mint(t, ad)
			_, err = a.SetUser(ctx, ad, e.Account, user, other)
			damaged("SetUser", err)
			_, err = a.HasRecord(ctx, ad)
			damaged("HasRecord", err)
			damaged("DeprovisionIfUser", a.DeprovisionIfUser(ctx, ad, user))
			var revoked []string
			withRevoker := a.WithRevoker(func(_ context.Context, _ admin.NameLock, u string) error { revoked = append(revoked, u); return nil })
			if err := withRevoker.Deprovision(ctx, ad); err == nil || !strings.Contains(err.Error(), "damaged") || len(revoked) != 0 {
				t.Errorf("Deprovision: %v, revoked %v", err, revoked)
			}
			if _, err := a.ResolveInbox(ctx, ad.String()); err == nil || !strings.Contains(err.Error(), "damaged") {
				t.Errorf("ResolveInbox: %v", err)
			}
			if ok, err := a.Exists(ctx, ad); err != nil || !ok {
				t.Errorf("Exists: %v %v", ok, err)
			}
			if _, err := a.Provision(ctx, ad, other, e.Account, "", admin.Meta{}); err == nil {
				t.Error("Provision took the address of an endpoint that is there")
			}

			recs, bad, err := a.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, b := range bad {
				found = found || b.Key == ad.Flat()
			}
			for _, r := range recs {
				if r.Instance == c.name {
					t.Errorf("List gives the damaged entry as a record: %+v", r)
				}
			}
			if !found || len(recs) != 1 || recs[0].User != goodUser {
				t.Errorf("List: records %+v, bad %+v", recs, bad)
			}
			snap, err := a.Audit(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found = false
			for _, b := range snap.BadRecords {
				found = found || b.Key == ad.Flat()
			}
			if !found || len(snap.Records) != 1 {
				t.Errorf("Audit: records %+v, bad %+v", snap.Records, snap.BadRecords)
			}

			_, err = a.Suspend(ctx, ad)
			damaged("Suspend", err)
			s, err := js.Stream(ctx, "KV_"+store.DirectoryBucket)
			if err != nil {
				t.Fatal(err)
			}
			info, err := s.Info(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if info.State.LastSeq != ack.Sequence {
				t.Errorf("the directory was written: last sequence %d, was %d", info.State.LastSeq, ack.Sequence)
			}
		})
	}
}
