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

// damageRecord stores a message at a's directory key that is no entry: the current value with a server's header.
func (h *fleetEnv) damageRecord(a sap.Address) {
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
		Header: nats.Header{"Nats-Stream": {"s"}}, Data: rec.Value()}); err != nil {
		h.t.Fatal(err)
	}
}

// A damaged directory record is shown by endpoint list, and refused by the commands that act on the
// endpoint's key: they say so and change nothing.
func TestDamagedRecordIsShownAndRefused(t *testing.T) {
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
	h.damageRecord(a)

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
		{"endpoint", "delete", a.String(), "--yes"},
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
