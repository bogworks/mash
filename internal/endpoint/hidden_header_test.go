package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/testenv"
)

// hiddenCases are header lines after a good sender header, by which the client library does not show the whole block.
func hiddenCases(to string, seq uint64, at time.Time) map[string]string {
	four := fmt.Sprintf("\r\nNats-Stream: %s\r\nNats-Subject: %s\r\nNats-Sequence: %d\r\nNats-Time-Stamp: %s",
		taddr(to).InboxStream(), taddr(to).MailSubject(), seq, at.UTC().Format(time.RFC3339Nano))
	return map[string]string{
		"an empty line":                                     "\r\n\r\nZz: y",
		"a line without a colon":                            "\r\nnocolon",
		"the server's headers, then an empty line":          four + "\r\n\r\nZz: y",
		"short lines, the server's headers, an empty line":  strings.Repeat("\na:b", 100) + four + "\n\nZz: y",
		"the server's headers in short lines, an empty one": strings.NewReplacer(": ", ":", "\r", "").Replace(four) + "\n\nZz:y",
	}
}

// storeHidden stores a message signed by from for to an hour ago, with tail after its sender header: in to's inbox, or in
// from's own and from there, as the server's answer to a request, in to's.
func (f *fixture) storeHidden(t *testing.T, from, to, tail string, routed bool) {
	t.Helper()
	nc := f.e.RawHeaderConn(t, f.creds[from], tkey(from))
	at, subj := to, taddr(to).MailSubject()
	h, err := identity(t, f.creds[from]).Sign(subj, []byte("HIDDEN"), tkey(from), time.Now().Add(-time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	if routed {
		at = from
	}
	m := &nats.Msg{Subject: taddr(at).MailSubject(), Header: nats.Header{sap.HeaderName: {h.Encode() + testenv.RawHeader(tail)}}, Data: []byte("HIDDEN")}
	r, err := nc.RequestMsg(m, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !routed {
		return
	}
	var ack struct{ Seq uint64 }
	if err := json.Unmarshal(r.Data, &ack); err != nil || ack.Seq == 0 {
		t.Fatalf("not stored: %s", r.Data)
	}
	before := lastInboxSeq(t, f, to)
	body := fmt.Appendf(nil, `{"seq":%d}`, ack.Seq)
	if err := nc.PublishRequest("$JS.API.DIRECT.GET."+taddr(from).InboxStream(), subj, body); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); lastInboxSeq(t, f, to) == before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the answer was not stored")
		}
	}
}

// wantNotMail checks every reader of a's inbox: message seq is refused, and the good message good is there.
func wantNotMail(t *testing.T, c *Endpoint, seq, good uint64) {
	t.Helper()
	ctx := context.Background()
	var rf *RefusedMessageError
	if m, err := c.Read(ctx, seq); !errors.As(err, &rf) || rf.Class != ClassNotVerified {
		t.Errorf("read #%d: %+v %v", seq, m, err)
	}
	r, err := c.ReadInbox(ctx, InboxQuery{Limit: 10})
	if err != nil {
		t.Fatalf("inbox: %v", err)
	}
	seen := false
	for _, m := range r.Mail {
		if m.Seq == good && m.Refused == "" {
			seen = true
		} else if m.Seq != seq || m.Refused != ClassNotVerified || m.From != "?" || len(m.Body) > 0 {
			t.Errorf("listed %+v", m)
		}
	}
	if !seen {
		t.Errorf("the good message is not listed: %+v", r.Mail)
	}
	ms, err := c.Inbox(ctx, 10)
	if err != nil || len(ms) != 1 || ms[0].Seq != good {
		t.Errorf("inbox above: %+v %v", ms, err)
	}
	if _, err := c.viaOrigin(ctx, seq); err == nil || !strings.Contains(err.Error(), "names no sender") {
		t.Errorf("a relay of it: %v", err)
	}
	if _, err := c.TakeCredentials(ctx); err != nil {
		t.Errorf("credentials: %v", err)
	}
}

// A message whose headers are not all shown is not mail: not for a running session, not for a reader, and not for the
// scan of the stored mail, which goes on past it. What an endpoint may not send directly it cannot send as an answer.
func TestMailWithHiddenHeadersIsRefused(t *testing.T) {
	for name := range hiddenCases("a", 1, time.Now()) {
		for _, routed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, routed %v", name, routed), func(t *testing.T) {
				t.Parallel()
				f := newFixture(t, "a", "b")
				from := "b"
				if routed {
					f.restrictedSender(t, "s")
					from = "s"
				}
				tail := hiddenCases("a", 1, time.Now().Add(-time.Hour))[name]
				f.storeHidden(t, from, "a", tail, routed)
				b := f.client(t, "b")
				good, err := b.Send(context.Background(), tdot("a"), "good one", 0)
				if err != nil {
					t.Fatal(err)
				}
				cfg := f.cfgState("a", t.TempDir(), true)
				read, err := OpenClient(context.Background(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(read.Close)
				wantNotMail(t, read, 1, good) // no session has seen it yet

				ep, ev, _ := serveCfg(t, cfg) // the scan
				if got := ev.waitFor(t, 1, 10*time.Second); !strings.Contains(got[0], "good one") {
					t.Fatalf("delivered %q", got)
				}
				wantNotMail(t, ep, 1, good)

				tail = hiddenCases("a", good+1, time.Now().Add(-time.Hour))[name]
				f.storeHidden(t, from, "a", tail, routed) // delivery
				if _, err := b.Send(context.Background(), tdot("a"), "good two", 0); err != nil {
					t.Fatal(err)
				}
				if got := ev.waitFor(t, 2, 10*time.Second); !strings.Contains(got[1], "good two") || strings.Contains(strings.Join(got, ""), "HIDDEN") {
					t.Fatalf("delivered %q", got)
				}
				if !ep.malformedListed(1) || !ep.malformedListed(good+1) {
					t.Error("not recorded as refused")
				}
			})
		}
	}
}

// Another client may write a header line without the space after the colon, as the Java client does. Its mail arrives.
func TestMailWithOtherHeaderSpacingArrives(t *testing.T) {
	f := newFixture(t, "a", "b")
	a, ev := f.run(t, "a")
	subj := taddr("a").MailSubject()
	h, err := identity(t, f.creds["b"]).Sign(subj, []byte("spaced"), tkey("b"), time.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	publishRaw(t, f.e.RawHeaderConn(t, f.creds["b"], tkey("b")), subj, h.Encode()+testenv.RawHeader("\r\nMash-Kind:fyi\r\nX-One:1\r\nX-Two:2"), "spaced")
	if got := ev.waitFor(t, 1, 5*time.Second); !strings.Contains(got[0], "[verified]") || !strings.Contains(got[0], "spaced") {
		t.Fatalf("delivered %q", got)
	}
	if m, err := a.Read(context.Background(), 1); err != nil || m.Trust != sap.TrustVerified || m.Kind.String() != "fyi" {
		t.Fatalf("read: %+v %v", m, err)
	}
}

// A message that cannot be read again is neither delivered nor refused: it is tried again until it can.
func TestDeliveryWaitsForAFailedCheck(t *testing.T) {
	f := newFixture(t, "a", "b")
	cfg := f.cfgState("a", t.TempDir(), true)
	ep, ev, buf, _, _ := serveLogged(t, cfg, nil)
	js := f.adminJS(t)
	direct := func(on bool) {
		t.Helper()
		s, err := js.Stream(context.Background(), taddr("a").InboxStream())
		if err != nil {
			t.Fatal(err)
		}
		c := s.CachedInfo().Config
		c.AllowDirect = on
		if _, err := js.UpdateStream(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	direct(false) // nobody answers the read
	seq, err := f.client(t, "b").Send(context.Background(), tdot("a"), "patience", 0)
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); strings.Count(buf.String(), "tried again") < 2; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not tried twice: %s", buf)
		}
	}
	if got := ev.all(); len(got) > 0 || ep.malformedListed(seq) {
		t.Fatalf("delivered %q, refused %v", got, ep.malformedListed(seq))
	}
	direct(true)
	if got := ev.waitFor(t, 1, 20*time.Second); !strings.Contains(got[0], "patience") {
		t.Fatalf("delivered %q", got)
	}
	var s jetstream.Stream
	if s, err = js.Stream(context.Background(), taddr("a").InboxStream()); err != nil || s.CachedInfo().State.Msgs != 1 {
		t.Fatalf("the inbox: %v", err)
	}
}
