package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/store"
)

// otherName is a name that the key library takes for a user key and that is no user key mash can have made.
func otherName(t *testing.T) string {
	t.Helper()
	kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kp.PublicKey()
	if err != nil || !nkeys.IsValidPublicUserKey(pub) {
		t.Fatalf("no valid user key: %v", err)
	}
	return pub
}

// The names in the issue record that are no user key of mash are skipped, as in 0.6.6.
func TestIssueRecordNamesThatAreNoUserKeyOfMashAreSkipped(t *testing.T) {
	t.Run("endpoint reissue and delete", func(t *testing.T) {
		h := newFleetEnv(t)
		fakeRevoke(t, nil)
		setFakeAcked(t, 3)
		out := t.TempDir()
		a := ad("rot")
		_, oldFile, _ := epKey(t, out, "old")
		if _, se, code := h.run("endpoint", "create", a.String(), "--out", filepath.Join(out, "old.join"), "--public-key", oldFile); code != 0 {
			t.Fatalf("create: %d %q", code, se)
		}
		h.putUnsignedIssued(otherName(t))
		_, newFile, _ := epKey(t, out, "new")
		if _, se, code := h.run("endpoint", "reissue", a.String(), "--out", filepath.Join(out, "new.join"), "--public-key", newFile); code != 0 || strings.Contains(se, "not checked") {
			t.Errorf("reissue: %d %q", code, se)
		}
		if _, se, code := h.run("endpoint", "delete", a.String(), "--yes"); code != 0 {
			t.Errorf("delete: %d %q", code, se)
		}
	})
	t.Run("doctor", func(t *testing.T) {
		e := newXYEnv(t)
		before, beforeErr, beforeCode := e.run("doctor")
		nc, err := nats.Connect(e.srv.ClientURL(), natsauth.UserCredentials(e.pl.Creds))
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		js, err := jetstream.New(nc)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.Publish(context.Background(), "$KV."+store.IssuedBucket+"."+otherName(t), []byte("junk")); err != nil {
			t.Fatal(err)
		}
		after, afterErr, afterCode := e.run("doctor")
		if beforeCode != 0 || afterCode != beforeCode || after != before || afterErr != beforeErr {
			t.Errorf("doctor before: %d %q %q\nafter: %d %q %q", beforeCode, before, beforeErr, afterCode, after, afterErr)
		}
	})
	t.Run("a connected user's key", func(t *testing.T) {
		if got := shownKey(otherName(t)); got != notUserKey {
			t.Errorf("shown as %d bytes", len(got))
		}
	})
}

// mash issues to no such key, as in 0.6.6: create and reissue refuse it as any other value that is no user public key,
// before anything is signed or stored.
func TestEndpointIssuesToNoKeyMashCannotHaveMade(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	setFakeAcked(t, 3)
	out := t.TempDir()
	have, fresh := ad("have"), ad("fresh")
	_, oldFile, _ := epKey(t, out, "old")
	if _, se, code := h.run("endpoint", "create", have.String(), "--out", filepath.Join(out, "old.join"), "--public-key", oldFile); code != 0 {
		t.Fatalf("create: %d %q", code, se)
	}
	given := filepath.Join(out, "given.pub")
	write := func(value string) {
		if err := os.WriteFile(given, []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ verb, addr string }{{"create", fresh.String()}, {"reissue", have.String()}} {
		run := func() (string, int) {
			_, se, code := h.run("endpoint", c.verb, c.addr, "--out", filepath.Join(out, c.verb+".join"), "--public-key", given)
			return se, code
		}
		write("UABC")
		wantErr, wantStatus := run()
		if wantStatus == 0 || !strings.Contains(wantErr, "does not hold a NATS user public") {
			t.Fatalf("%s of a value that is no key: %d %q", c.verb, wantStatus, wantErr)
		}
		write(otherName(t))
		before := epSnapshot(t, h, out, h.dir)
		if se, code := run(); code != wantStatus || se != wantErr {
			t.Errorf("%s: %d %.200q, want %d %q", c.verb, code, se, wantStatus, wantErr)
		}
		if after := epSnapshot(t, h, out, h.dir); after != before {
			t.Errorf("%s stored or wrote something", c.verb)
		}
	}
}
