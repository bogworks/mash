package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/store"
)

// Entries the administrator did not sign neither stop a removal nor choose the key it cancels: a full history of them in
// the issue record, dated in the future and naming another endpoint, and a final one in the list of retired names. The
// name of an endpoint that never existed stays refused by one, and is shown without a key.
func TestEndpointDeleteIgnoresUnsignedEntries(t *testing.T) {
	ctx := context.Background()
	h := newFleetEnv(t)
	h.seedMeta(ad("n"), admin.Meta{}, nil)
	h.seedMeta(ad("other"), admin.Meta{}, nil)
	_, pub := h.credsClaims(ad("n"))
	_, other := h.credsClaims(ad("other"))
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	put := func(bucket, key string, v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.Publish(ctx, "$KV."+bucket+"."+key, b); err != nil {
			t.Fatal(err)
		}
	}
	for range store.IssuedHistory {
		put(store.IssuedBucket, pub, store.Issued{PublicKey: other, Address: ad("other").String(), Kind: store.IssuedEndpoint, IssuedAt: "2999-01-01T00:00:00Z"})
	}
	for _, name := range []string{"n", "free"} {
		a := ad(name)
		put(store.RetiredBucket, a.Flat(), store.Retired{Owner: a.Owner, Group: a.Group, Instance: a.Instance, User: other, RetiredAt: "2026-01-01T00:00:00Z", State: store.RetiredFinal})
	}

	out, errb, code := h.run("doctor", "--detail", "--json")
	if code != 0 {
		t.Errorf("doctor: %d %s %s", code, out, errb)
	}
	if strings.Contains(out+errb, "unreadable") {
		t.Errorf("doctor: %s %s", out, errb)
	}

	calls := fakeRevoke(t, nil)
	out, errb, code = h.run("endpoint", "delete", "o.g.n", "--yes")
	if code != 0 || len(*calls) != 1 || len((*calls)[0].users) != 1 || (*calls)[0].users[0] != pub {
		t.Fatalf("delete: %d %q %q calls %+v", code, out, errb, *calls)
	}
	noSecrets(t, out, errb)
	if at := (*calls)[0].at; !at.Equal(ctl.RevokedForAll) || strings.Contains(errb, "warning") {
		t.Errorf("cancelled up to %s, stderr %q", at, errb)
	}
	if _, ok := h.record(ad("n")); ok {
		t.Error("the directory record is still there")
	}
	if _, ok := h.record(ad("other")); !ok {
		t.Error("the endpoint the false entries name lost its record")
	}
	snap, err := h.adminOf().Audit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, m := range snap.Retired.Markers {
		switch m.Key {
		case ad("n").Flat():
			seen++
			if m.Unsigned || m.Marker.User != pub || m.Marker.IsPending() {
				t.Errorf("the removed endpoint's marker: %+v", m)
			}
		case ad("free").Flat():
			seen++
			if !m.Unsigned || m.Marker.User != "" {
				t.Errorf("the false marker: %+v", m)
			}
		}
	}
	if seen != 2 {
		t.Errorf("markers: %+v", snap.Retired.Markers)
	}

	for _, name := range []string{"n", "free"} {
		out, errb, code = h.run("endpoint", "create", "o.g."+name)
		if code != 1 || !strings.Contains(unfold(errb), "its address cannot be used again") {
			t.Errorf("create %s: %d %q %q", name, code, out, errb)
		}
	}
	if len(*calls) != 1 {
		t.Errorf("more was revoked: %+v", *calls)
	}
}
