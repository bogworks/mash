package admin_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/admin"
)

func TestPublishMailStoresHeadersAndBody(t *testing.T) {
	e, a, js := setup(t)
	ctx := context.Background()
	provisionFor(t, e, a, "alpha")
	hdr := nats.Header{}
	hdr.Set("Mash-Credential", "1")
	hdr.Set("Mash-Kind", "fyi")
	seq, err := a.PublishMail(ctx, ep(t, "alpha"), hdr, []byte("body"))
	if err != nil || seq != 1 {
		t.Fatalf("PublishMail: %d %v", seq, err)
	}
	s, err := js.Stream(ctx, "inbox-o_dev_alpha")
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.GetMsg(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	if string(m.Data) != "body" || m.Header.Get("Mash-Credential") != "1" || m.Header.Get("Mash-Kind") != "fyi" {
		t.Errorf("stored %q %v", m.Data, m.Header)
	}
	if m.Header.Get("Agent-Sender") != "" {
		t.Errorf("the message names a sender: %v", m.Header)
	}
	if len(hdr) != 2 {
		t.Errorf("the caller's header was changed: %v", hdr)
	}
}

func TestPublishMailRefusedWhenParkedOrMissing(t *testing.T) {
	e, a, _ := setup(t)
	ctx := context.Background()
	provisionFor(t, e, a, "alpha")
	if _, err := a.Suspend(ctx, ep(t, "alpha")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha", "nobody"} {
		if _, err := a.PublishMail(ctx, ep(t, name), nil, []byte("x")); !errors.Is(err, admin.ErrInboxTakesNoMail) {
			t.Errorf("%s: %v, want ErrInboxTakesNoMail", name, err)
		}
	}
}

func TestMailByIDReadsTheBodyOfTheMatchingMessage(t *testing.T) {
	e, a, _ := setup(t)
	ctx := context.Background()
	provisionFor(t, e, a, "alpha")
	send := func(id, body string, hdrs ...string) {
		t.Helper()
		h := nats.Header{}
		for _, k := range hdrs {
			h.Set(k, "1")
		}
		h.Set("Nats-Msg-Id", id)
		if _, err := a.PublishMail(ctx, ep(t, "alpha"), h, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	send("one", "first", "Mash-Credential")
	send("two", "second", "Mash-Credential")
	send("three", "no header")
	since := time.Now()

	body, found, err := a.MailByID(ctx, ep(t, "alpha"), "Mash-Credential", "one", since)
	if err != nil || !found || string(body) != "first" {
		t.Errorf("one: %q %v %v", body, found, err)
	}
	if ok, err := a.HasMail(ctx, ep(t, "alpha"), "Mash-Credential", "two", since); err != nil || !ok {
		t.Errorf("HasMail two: %v %v", ok, err)
	}
	for _, id := range []string{"three", "nothing"} {
		if body, found, err := a.MailByID(ctx, ep(t, "alpha"), "Mash-Credential", id, since); err != nil || found || body != nil {
			t.Errorf("%s: %q %v %v, want none", id, body, found, err)
		}
	}
	if _, found, err := a.MailByID(ctx, ep(t, "nobody"), "Mash-Credential", "one", since); err != nil || found {
		t.Errorf("a missing inbox: %v %v", found, err)
	}
	// A message stored long before since is not read.
	if _, found, err := a.MailByID(ctx, ep(t, "alpha"), "Mash-Credential", "one", since.Add(time.Hour)); err != nil || found {
		t.Errorf("an old message: %v %v", found, err)
	}
}
