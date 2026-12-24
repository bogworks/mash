package main

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/apply"
)

// A hint that names an endpoint command keeps the global flags the person gave (#2927): without them the command may act
// on another setup. These give --config-dir and assert the whole command.

func TestHintOfRenewKeepsGlobalFlags(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	dir := " --config-dir " + shellQuote(h.dir)
	_, se, code := h.run("endpoint", "renew", a.String(), "--wait", "0s", "--config-dir", h.dir)
	if want := "mashctl endpoint renew " + a.String() + dir; code != 1 || !hinted(se, want) {
		t.Errorf("renew: %d %q, want hint %q", code, se, want)
	}
}

func TestHintOfDoctorKeepsGlobalFlags(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	if err := js.DeleteStream(context.Background(), a.InboxStream()); err != nil {
		t.Fatal(err)
	}
	_, se, code := h.run("doctor", "--config-dir", h.dir)
	if want := "mashctl endpoint delete " + a.String() + " --config-dir " + shellQuote(h.dir); code != 1 || se != "hint: "+want+"\n" {
		t.Errorf("doctor: %d %q, want hint %q", code, se, want)
	}
}

func TestHintOfARevokedKeyKeepsGlobalFlags(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	pub := h.seedNoRecord(a)
	file := pubFile(t, pub)
	fakeKeyRevokedAt(t, pub, time.Now().Add(-time.Hour))
	out := t.TempDir() + "/x.join"
	reissue := "mashctl endpoint reissue " + a.String()
	dir := " --config-dir " + shellQuote(h.dir)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"create"}, reissue + dir},
		{[]string{"reissue"}, reissue + dir},
		{[]string{"create", "--dry-run"}, reissue + dir}, // another command than the one run: not a repeat of it
		{[]string{"reissue", "--dry-run"}, reissue + " --dry-run" + dir},
	} {
		args := append([]string{"endpoint", c.args[0], a.String(), "--out", out, "--public-key", file, "--config-dir", h.dir}, c.args[1:]...)
		if _, se, code := h.run(args...); code != 1 || !hinted(se, c.want) {
			t.Errorf("%v: %d %q, want hint %q", c.args, code, se, c.want)
		}
	}
}

func TestHintOfAMissingEndpointKeepsGlobalFlags(t *testing.T) {
	h := newFleetEnv(t)
	want := "mashctl endpoint list --config-dir " + shellQuote(h.dir)
	for _, verb := range []string{"show", "renew", "reissue", "delete", "suspend"} {
		if _, se, code := h.run("endpoint", verb, ad("nobody").String(), "--config-dir", h.dir); code != 1 || !hinted(se, want) {
			t.Errorf("%s: %d %q, want hint %q", verb, code, se, want)
		}
	}
	// The address given as an option: the hint is the person's command with the address in its place.
	_, se, code := h.run("endpoint", "delete", "--address", ad("bob").String(), "--config-dir", h.dir)
	if want := "mashctl endpoint delete " + ad("bob").String() + " --config-dir " + shellQuote(h.dir); code != 2 || !hinted(se, want) {
		t.Errorf("--address: %d %q, want hint %q", code, se, want)
	}
}
