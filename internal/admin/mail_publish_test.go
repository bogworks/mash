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

// Someone who stores a message under an id first gets the later publish dropped: PublishMail says so, and HasMail does
// not take the other message for it.
func TestPublishMailDuplicateIDIsNotSent(t *testing.T) {
	e, a, _ := setup(t)
	ctx := context.Background()
	provisionFor(t, e, a, "alpha")
	hdr := nats.Header{}
	hdr.Set("Mash-Credential", "1")
	hdr.Set("Nats-Msg-Id", "the-id")
	start := time.Now()
	if _, err := a.PublishMail(ctx, ep(t, "alpha"), hdr, []byte("junk")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PublishMail(ctx, ep(t, "alpha"), hdr, []byte("real")); !errors.Is(err, admin.ErrDuplicateMail) {
		t.Errorf("duplicate: %v", err)
	}
	for body, want := range map[string]bool{"real": false, "junk": true} {
		held, err := a.HasMail(ctx, ep(t, "alpha"), "Mash-Credential", "the-id", start, func(b []byte) bool { return string(b) == body })
		if err != nil || held != want {
			t.Errorf("%s: held %v %v", body, held, err)
		}
	}
}
