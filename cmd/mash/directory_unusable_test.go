package main

import (
	"context"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
)

// unsign stores the named endpoints' directory entries again as they are, without the signature.
func (w *world) unsign(t *testing.T, names ...string) {
	t.Helper()
	ctx := context.Background()
	js, err := jetstream.New(w.e.Conn(t, w.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(ctx, store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		e, err := kv.Get(ctx, tAddr(n).Flat())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := kv.Put(ctx, tAddr(n).Flat(), e.Value()); err != nil {
			t.Fatal(err)
		}
	}
}

// When no entry of the directory is usable, status and doctor say so once, with the server's version. When one is not,
// its own endpoint is told, and the others see nothing.
func TestStatusAndDoctorSayTheDirectoryIsUnusable(t *testing.T) {
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") } // doctor folds a long line
	w := newWorld(t, "a", "b")
	line := "the endpoint records are not signed yet (server " + w.e.Conn(t, w.e.AdminCreds).ConnectedServerVersion() + "); after the upgrade the administrator runs this once: `go run github.com/bogworks/mash/scripts/signrecords@v0.6.6`"
	w.unsign(t, "a", "b")
	for _, args := range [][]string{{"status"}, {"status", "--json"}, {"doctor"}} {
		r := runMash(w.env["a"], args...)
		if out := flat(r.out + r.errs); r.code == 0 || strings.Count(out, line) != 1 {
			t.Errorf("%v: exit %d %q", args, r.code, out)
		}
	}

	w = newWorld(t, "a", "b")
	w.unsign(t, "a")
	r := runMash(w.env["a"], "status")
	if out := flat(r.out + r.errs); r.code == 0 || strings.Contains(out, "not signed yet") || !strings.Contains(out, "the directory record of "+tTo("a")+" is damaged") {
		t.Errorf("its own entry: exit %d %q", r.code, out)
	}
	r = runMash(w.env["b"], "status")
	if out := r.out + r.errs; strings.Contains(out, "record") {
		t.Errorf("another endpoint's entry: %q", out)
	}
}
