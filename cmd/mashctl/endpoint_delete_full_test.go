package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// With the list of retired names, the issue record and the directory all full, a removal cancels the key and stops: it
// says what is left, doctor names the endpoint, and its name stays taken, also when its record is overwritten meanwhile.
// With room again the same command finishes it.
func TestEndpointDeleteWithFullLists(t *testing.T) {
	ctx := context.Background()
	prevRevoke, prevRevoked := revokeUsers, keyRevoked
	revokeUsers, keyRevoked = revokeUserKeys, revokedInAccount
	t.Cleanup(func() { revokeUsers, keyRevoked = prevRevoke, prevRevoked })
	w := newConfWorld(t, true)
	names := []string{"acme.demo.first", "acme.demo.second"}
	addr := func(n string) sap.Address {
		a, err := sap.ParseAddress(n)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	for _, n := range names {
		w.do("endpoint", "create", n)
	}
	w.do("endpoint", "create", "acme.demo.gone")
	w.do("endpoint", "delete", "acme.demo.gone", "--yes")
	creds := filepath.Join(t.TempDir(), "kept")
	b, err := os.ReadFile(filepath.Join(w.a.env["MASH_CONFIG_DIR"], names[0]+".creds"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(creds, b, 0o600); err != nil {
		t.Fatal(err)
	}
	limit := func(full bool) {
		t.Helper()
		for _, bucket := range []string{store.RetiredBucket, store.IssuedBucket, store.DirectoryBucket} {
			s, err := w.js.Stream(ctx, "KV_"+bucket)
			if err != nil {
				t.Fatal(err)
			}
			cfg := s.CachedInfo().Config
			if cfg.MaxBytes = 16 << 20; full {
				cfg.MaxBytes = int64(s.CachedInfo().State.Bytes)
			}
			if _, err := w.js.UpdateStream(ctx, cfg); err != nil {
				t.Fatal(err)
			}
		}
	}
	refused := func(args ...string) string {
		t.Helper()
		r := w.run(args...)
		if r.code != 1 || r.out != "" {
			t.Fatalf("%v: exit %d %q %q", args, r.code, r.out, r.errs)
		}
		t.Logf("%v: %s", args, r.errs)
		return strings.Join(strings.Fields(r.errs), " ")
	}
	doctorSays := func(want string) {
		t.Helper()
		if r := w.run("doctor"); r.code != 1 || !strings.Contains(strings.Join(strings.Fields(r.out), " "), want) {
			t.Errorf("doctor: exit %d %q lacks %q", r.code, r.out, want)
		}
	}

	limit(true)
	for _, n := range names {
		errs := refused("endpoint", "delete", n, "--yes")
		if want := "error: " + n + " is partly deleted: its key is cancelled, but the retired names are full; raise the max bytes of KV_mash-retired and delete it again"; !strings.Contains(errs, want) {
			t.Errorf("%q lacks %q", errs, want)
		}
		if want := "hint: mashctl endpoint delete " + n; !strings.Contains(errs, want) {
			t.Errorf("%q lacks %q", errs, want)
		}
		if _, _, err := w.adm.UserOf(ctx, addr(n)); err != nil {
			t.Errorf("the record of %s: %v", n, err)
		}
		if _, err := w.js.Stream(ctx, addr(n).InboxStream()); err != nil {
			t.Errorf("the inbox of %s: %v", n, err)
		}
	}
	if nc, err := nats.Connect(w.url, nats.UserCredentials(creds), nats.NoReconnect(), nats.Timeout(5*time.Second)); err == nil {
		nc.Close()
		t.Error("the credential of the endpoint still connects")
	}
	doctorSays("the keys of 2 endpoints are cancelled: " + strings.Join(names, ", "))
	doctorSays("the issue record is 100% full")
	for _, n := range append([]string{"acme.demo.new"}, names...) {
		refused("endpoint", "create", n)
	}

	// Another endpoint puts something else in the second one's place.
	if _, err := w.js.Publish(ctx, "$KV."+store.DirectoryBucket+"."+addr(names[1]).Flat(), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	limit(false)
	doctorSays("the key of 1 endpoint is cancelled: " + names[0])
	doctorSays("1 endpoint record is unreadable: " + names[1])
	for _, n := range names {
		refused("endpoint", "create", n)
	}

	w.do("endpoint", "delete", names[0], "--yes")
	if s, err := w.adm.RetireState(ctx, addr(names[0])); err != nil || s != store.RetiredFinal {
		t.Errorf("the retired name: %q %v", s, err)
	}
	if _, _, err := w.adm.UserOf(ctx, addr(names[0])); err == nil {
		t.Error("the directory record is still there")
	}
	refused("endpoint", "create", names[0])
	if r := w.run("doctor"); strings.Contains(r.out, "cancelled") {
		t.Errorf("doctor: %q", r.out)
	}
}

// Without a key to cancel, a full list stops a removal before anything is changed.
func TestDeprovisionWithoutARevokerOnAFullList(t *testing.T) {
	ctx := context.Background()
	h := newFleetEnv(t)
	h.seedMeta(ad("n"), admin.Meta{}, nil)
	adm := h.adminOf()
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	s, err := js.Stream(ctx, "KV_"+store.RetiredBucket)
	if err != nil {
		t.Fatal(err)
	}
	cfg := s.CachedInfo().Config
	cfg.MaxBytes = 1
	if _, err := js.UpdateStream(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := adm.Deprovision(ctx, ad("n")); err == nil || !strings.Contains(err.Error(), "nothing was changed") || admin.IsPartial(err) {
		t.Errorf("deprovision: %v", err)
	}
	if _, ok := h.record(ad("n")); !ok {
		t.Error("the directory record is gone")
	}
}
