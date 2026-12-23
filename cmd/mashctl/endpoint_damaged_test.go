package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// restoreRecord stores a's current record again with the headers hdr and nothing else.
func (h *fleetEnv) restoreRecord(a sap.Address, hdr nats.Header) {
	h.t.Helper()
	ctx := context.Background()
	js, err := jetstream.New(h.e.Conn(h.t, h.e.AdminCreds))
	if err != nil {
		h.t.Fatal(err)
	}
	kv, err := js.KeyValue(ctx, store.DirectoryBucket)
	if err != nil {
		h.t.Fatal(err)
	}
	rec, err := kv.Get(ctx, a.Flat())
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := js.PublishMsg(ctx, &nats.Msg{Subject: "$KV." + store.DirectoryBucket + "." + a.Flat(),
		Header: hdr, Data: rec.Value()}); err != nil {
		h.t.Fatal(err)
	}
}

// A damaged directory record is shown by endpoint list, and refused by the commands that act on the
// endpoint's key: they say so and change nothing. Only endpoint delete goes on (endpoint_delete_damaged_test.go).
func TestDamagedRecordIsShownAndRefused(t *testing.T) {
	for name, hdr := range map[string]nats.Header{"a server's header": {"Nats-Stream": {"s"}}, "no signature": nil} {
		t.Run(name, func(t *testing.T) { testDamagedRecord(t, hdr) })
	}
}

func testDamagedRecord(t *testing.T, hdr nats.Header) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	setFakeAcked(t, 3)
	out := t.TempDir()
	a, b := ad("dam"), ad("fine")
	_, oldFile, _ := epKey(t, out, "old")
	_, fineFile, _ := epKey(t, out, "fine")
	for f, x := range map[string]sap.Address{oldFile: a, fineFile: b} {
		if _, se, code := h.run("endpoint", "create", x.String(), "--out", filepath.Join(out, x.Instance+".join"), "--public-key", f); code != 0 {
			t.Fatalf("create: %q", se)
		}
	}
	role := "reviewer"
	if _, err := h.adminOf().SetMeta(context.Background(), a, admin.MetaUpdate{Role: &role}); err != nil {
		t.Fatal(err)
	}
	h.restoreRecord(a, hdr)

	so, se, code := h.run("endpoint", "list")
	if code != 0 || !strings.Contains(se, "skipping directory record "+a.Flat()) {
		t.Fatalf("list: %d %q %q", code, so, se)
	}
	for _, l := range strings.Split(so, "\n") {
		if strings.Contains(l, a.String()) != strings.Contains(l, "damaged") {
			t.Errorf("list line %q", l)
		}
	}
	if !strings.Contains(so, a.String()) || !strings.Contains(so, b.String()) {
		t.Errorf("list %q", so)
	}
	so, _, _ = h.run("endpoint", "list", "--json")
	var doc struct {
		Endpoints []struct {
			Address string
			Damaged bool
		}
	}
	if err := json.Unmarshal([]byte(so), &doc); err != nil || len(doc.Endpoints) != 2 {
		t.Fatalf("list --json: %q %v", so, err)
	}
	for _, x := range doc.Endpoints {
		if x.Damaged != (x.Address == a.String()) {
			t.Errorf("list --json: %+v", x)
		}
	}

	_, newFile, _ := epKey(t, out, "new")
	before := epSnapshot(t, h, out)
	for _, args := range [][]string{
		{"endpoint", "set", a.String(), "role=x"},
		{"endpoint", "suspend", a.String()},
		{"endpoint", "reissue", a.String()},
		{"endpoint", "reissue", a.String(), "--dry-run"},
		{"endpoint", "reissue", a.String(), "--out", filepath.Join(out, "new.join"), "--public-key", newFile},
	} {
		so, se, code := h.run(args...)
		if code != 1 || !strings.Contains(se, "the directory record ") || !strings.Contains(se, "is damaged") {
			t.Errorf("%v: %d %q %q", args, code, so, se)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("a refused command revoked %+v", *calls)
	}
	if epSnapshot(t, h, out) != before {
		t.Error("a refused command changed something")
	}
}

// When no record is usable doctor names the one cause, with the server's version, and does not list the records.
func TestStatusAndDoctorSayTheDirectoryIsUnusable(t *testing.T) {
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	setFakeAcked(t, 3)
	out := t.TempDir()
	for _, n := range []string{"one", "two"} {
		_, f, _ := epKey(t, out, n)
		if _, se, code := h.run("endpoint", "create", ad(n).String(), "--out", filepath.Join(out, n+".join"), "--public-key", f); code != 0 {
			t.Fatalf("create: %q", se)
		}
	}
	line := "the endpoint records are not signed yet (server " + h.e.Conn(t, h.e.AdminCreds).ConnectedServerVersion() + "); after the upgrade the administrator runs this once: `go run github.com/bogworks/mash/scripts/signrecords@v0.6.6`"
	h.restoreRecord(ad("one"), nil)
	so, se, _ := h.run("doctor")
	if got := flat(so + se); strings.Contains(got, line) || !strings.Contains(got, "1 endpoint record is unreadable") {
		t.Errorf("one of two: %q", got)
	}
	if so, se, code := h.run("status"); code != 0 || !strings.Contains(so, "ok, 1 endpoint,") {
		t.Errorf("status, one of two: exit %d %q %q", code, so, se)
	}
	h.restoreRecord(ad("two"), nil)
	// The issue record is signed, so these two were signed once.
	so, se, _ = h.run("doctor")
	if got := flat(so + se); strings.Contains(got, line) || !strings.Contains(got, "2 endpoint records are unreadable") {
		t.Errorf("both, with a signed issue record: %q", got)
	}
	// An older mashctl did not sign the issue record either.
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	for pub := range h.issued() {
		for range store.IssuedHistory {
			if _, err := js.Publish(context.Background(), "$KV."+store.IssuedBucket+"."+pub, []byte("{}")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if so, se, code := h.run("status"); code != 1 || strings.Count(flat(so), "not ok: "+line) != 1 || !strings.Contains(se, "hint: mashctl doctor") {
		t.Errorf("status, both: exit %d\n%s%s", code, so, se)
	}
	if so, _, code := h.run("status", "--json"); code != 1 || !strings.Contains(so, `"ready":false`) || !strings.Contains(so, line) {
		t.Errorf("status --json, both: exit %d %q", code, so)
	}
	so, se, code := h.run("doctor")
	if got := flat(so + se); code == 0 || strings.Count(got, line) != 1 || strings.Contains(got, "unreadable") || strings.Contains(got, "no endpoint record") {
		t.Errorf("both: exit %d\n%s%s", code, so, se)
	}
}
