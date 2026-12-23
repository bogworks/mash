package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sap"
)

const noServeWhy = "mash serve is not running, so duplicate mail may be counted as new"

func exactOf(t *testing.T, s string) bool {
	t.Helper()
	var m struct {
		Exact *bool `json:"exact"`
	}
	if err := json.Unmarshal([]byte(s), &m); err != nil || m.Exact == nil {
		t.Fatalf("no exact in %q (%v)", s, err)
	}
	return *m.Exact
}

// #958, REQ-011, on a real endpoint. serve running (a live lease), count not capped: the count is exact and prints as it
// always did; "exact": true in --json and nothing under --detail.
func TestInboxCountIsExactWithServeRunning(t *testing.T) {
	w, _ := hooklessWorld(t, 150*time.Millisecond)
	sendAndWaitSpooled(t, w, "the body")
	out, code := w.cli(t, "a", "inbox")
	if code != 0 || !strings.HasPrefix(out, "1 message for o.dev.a, 1 new, 0 urgent.\n\nNUMBER") {
		t.Fatalf("inbox: %d %q", code, out)
	}
	// Only the count line is compared: the SENT column of the table moves with the clock.
	if d, _ := w.cli(t, "a", "inbox", "--detail"); strings.SplitN(d, "\n", 2)[0] != strings.SplitN(out, "\n", 2)[0] || strings.Contains(d, "exact:") {
		t.Errorf("--detail on an exact count: %q, want the count line of %q and no exact: line", d, out)
	}
	if j, _ := w.cli(t, "a", "inbox", "--json"); !exactOf(t, j) {
		t.Errorf("--json: %s", j)
	}
}

// serve not running, mail waiting: "(counts may be off)" once, exact false, the reason under --detail, no extra line.
func TestInboxCountIsAboutWithoutServe(t *testing.T) {
	w := newWorld(t, "a", "b")
	if out, code := w.cli(t, "b", "send", tTo("a"), "hello"); code != 0 {
		t.Fatalf("send: %s", out)
	}
	out, code := w.cli(t, "a", "inbox")
	if code != 0 || !strings.HasPrefix(out, "1 message for o.dev.a, 1 new, 0 urgent (counts may be off).\n\nNUMBER") || strings.Contains(out, "approximate") {
		t.Fatalf("inbox: %d %q", code, out)
	}
	if d, _ := w.cli(t, "a", "inbox", "--detail"); !strings.HasPrefix(d, "1 message for o.dev.a, 1 new, 0 urgent (counts may be off).\nexact: no ("+noServeWhy+")\n\nNUMBER") {
		t.Errorf("--detail: %q", d)
	}
	if j, _ := w.cli(t, "a", "inbox", "--json"); exactOf(t, j) {
		t.Errorf("--json: %s", j)
	}
	// no mail, nothing to verify: exact
	if out, _ := w.cli(t, "b", "inbox"); out != "No messages for o.dev.b.\n" {
		t.Errorf("empty inbox: %q", out)
	}
}

// What the counts hold without serve, which the reason names (#2649): unsigned mail is not counted, and a copy of a
// signed message, which only serve drops, is.
func TestInboxCountWithoutServeHoldsCopiesAndNoUnsignedMail(t *testing.T) {
	w := newWorld(t, "a", "b")
	publishUnsigned(t, w, "a", "b", "unsigned body")
	if out, code := w.cli(t, "a", "inbox"); code != 0 || out != "No messages for o.dev.a.\n" {
		t.Fatalf("unsigned mail only: %d %q", code, out)
	}
	if out, code := w.cli(t, "b", "send", tTo("a"), "hello"); code != 0 { // message 2
		t.Fatalf("send: %s", out)
	}
	if out, _ := w.cli(t, "a", "inbox"); !strings.HasPrefix(out, "1 message for o.dev.a, 1 new, 0 urgent (counts may be off).\n") || strings.Contains(out, "unsigned") {
		t.Fatalf("unsigned and signed mail: %q", out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admin, err := jetstream.New(w.e.Conn(t, w.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	st, err := admin.Stream(ctx, tAddr("a").InboxStream())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := st.GetMsg(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	cp := nats.NewMsg(raw.Subject) // the stored bytes again, with no Nats-Msg-Id: the stream stores it as a new message
	cp.Data = raw.Data
	cp.Header.Set(sap.HeaderName, raw.Header.Get(sap.HeaderName))
	js, err := jetstream.New(w.e.ConnAs(t, w.env["b"]["MASH_CREDS"], tAddr("b").Flat()))
	if err != nil {
		t.Fatal(err)
	}
	if ack, err := js.PublishMsg(ctx, cp); err != nil || ack.Duplicate || ack.Sequence != 3 {
		t.Fatalf("copy: %+v %v", ack, err)
	}
	d, _ := w.cli(t, "a", "inbox", "--detail")
	if !strings.HasPrefix(d, "2 messages for o.dev.a, 2 new, 0 urgent (counts may be off).\nexact: no ("+noServeWhy+")\n\nNUMBER") {
		t.Errorf("with a copy: %q", d)
	}
	if strings.Contains(d, "unverified") {
		t.Errorf("the reason blames unverified mail, which is not counted: %q", d)
	}
}

// The count pass capped, serve running: the same words, and the reason names the cap. Capped without serve: said once, the cap first.
func TestInboxCountIsAboutWhenCapped(t *testing.T) {
	w, _ := hooklessWorld(t, 150*time.Millisecond)
	for i := 0; i < 4; i++ {
		if out, code := w.cli(t, "b", "send", tTo("a"), "m"); code != 0 {
			t.Fatalf("send: %s", out)
		}
	}
	defer endpoint.SetCountCaps(2, 1<<30)()
	out, _ := w.cli(t, "a", "inbox", "--limit", "1")
	if !strings.HasPrefix(out, "4 messages for o.dev.a, 4 new, 0 urgent (counts may be off).\n") {
		t.Fatalf("capped: %q", out)
	}
	if d, _ := w.cli(t, "a", "inbox", "--limit", "1", "--detail"); !strings.HasPrefix(d, "4 messages for o.dev.a, 4 new, 0 urgent (counts may be off).\nexact: no (only the oldest 2 messages were checked)\n\nNUMBER") {
		t.Errorf("--detail: %q", d)
	}
	if j, _ := w.cli(t, "a", "inbox", "--limit", "1", "--json"); exactOf(t, j) {
		t.Errorf("--json: %s", j)
	}
	defer endpoint.SetCountCaps(1, 1<<30)()
	nw := newWorld(t, "a", "b")
	for i := 0; i < 3; i++ {
		nw.cli(t, "b", "send", tTo("a"), "m")
	}
	d, _ := nw.cli(t, "a", "inbox", "--limit", "1", "--detail")
	if !strings.HasPrefix(d, "3 messages for o.dev.a, 3 new, 0 urgent (counts may be off).\n") || strings.Count(d, "may be off") != 1 ||
		!strings.Contains(d, "\nexact: no (only the oldest message was checked)\nexact: no ("+noServeWhy+")\n\nNUMBER") {
		t.Errorf("both: %q", d)
	}
}
