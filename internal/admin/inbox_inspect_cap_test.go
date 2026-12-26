package admin_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/testenv"
)

// seedCapInbox provisions o.dev.box and stores n messages; the sequences in bad carry an unparseable sender header
// (malformed, so refused), the others have none (not verified, so also refused but not malformed).
func seedCapInbox(t *testing.T, n int, bad map[int]bool) (*admin.Admin, context.Context) {
	t.Helper()
	e, a, js := setup(t)
	ctx := context.Background()
	_, user := e.Mint(t, ep(t, "box"))
	if _, err := a.Provision(ctx, ep(t, "box"), user, e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		m := &nats.Msg{Subject: ep(t, "box").MailSubject(), Data: []byte("x"), Header: nats.Header{}}
		if bad[i] {
			m.Header.Set(sap.HeaderName, "{not json")
		}
		if _, err := js.PublishMsg(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	return a, ctx
}

func TestInspectRefusedCountCap(t *testing.T) {
	defer admin.SetRefusedCountCap(10)()
	bad := map[int]bool{2: true, 5: true, 12: true, 15: true, 24: true}
	a, ctx := seedCapInbox(t, 25, bad) // newest 10 are 16..25: only 24 is malformed

	in, err := a.InspectInbox(ctx, ep(t, "box"), admin.InspectOptions{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !in.RefusedCapped || in.Malformed != 1 || in.Refused != 10 {
		t.Fatalf("capped %v malformed %d refused %d, want true 1 10", in.RefusedCapped, in.Malformed, in.Refused)
	}

	// a window over old messages: rows judged individually, counts unchanged
	old, err := a.InspectInbox(ctx, ep(t, "box"), admin.InspectOptions{From: 1, To: 6})
	if err != nil {
		t.Fatal(err)
	}
	if len(old.Messages) != 6 || old.Refused != 10 || old.Malformed != 1 || !old.RefusedCapped {
		t.Fatalf("old window: %d rows, refused %d, malformed %d, capped %v", len(old.Messages), old.Refused, old.Malformed, old.RefusedCapped)
	}
	for _, m := range old.Messages {
		if m.Reason == "" {
			t.Errorf("message %d has no reason: unsigned mail is refused", m.Seq)
		}
		if (m.Trust == "malformed") != bad[int(m.Seq)] {
			t.Errorf("message %d trust %q, malformed want %v", m.Seq, m.Trust, bad[int(m.Seq)])
		}
	}
	for i, m := range old.Messages {
		if m.Seq != uint64(i+1) {
			t.Errorf("row %d is sequence %d: want oldest first", i, m.Seq)
		}
	}

	// a window straddling the boundary lists old and counted rows once each
	mid, err := a.InspectInbox(ctx, ep(t, "box"), admin.InspectOptions{From: 14, To: 18})
	if err != nil || len(mid.Messages) != 5 || mid.Malformed != 1 || mid.Refused != 10 {
		t.Fatalf("straddling window: %+v %v", mid, err)
	}
}

// The walk never reads past the cap: with a cap of 2 over 3 stored messages, exactly 2 are read.
func TestInspectNeverReadsPastTheCap(t *testing.T) {
	defer admin.SetRefusedCountCap(2)()
	a, ctx := seedCapInbox(t, 3, nil)
	var reads atomic.Int64
	defer admin.SetInspectReadHook(func(uint64) { reads.Add(1) })()
	in, err := a.InspectInbox(ctx, ep(t, "box"), admin.InspectOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !in.RefusedCapped || in.Refused != 2 || len(in.Messages) != 2 || reads.Load() != 2 {
		t.Fatalf("capped %v refused %d rows %d reads %d, want true 2 2 2", in.RefusedCapped, in.Refused, len(in.Messages), reads.Load())
	}
}

func TestInspectRefusedNotCappedUnderTheCap(t *testing.T) {
	defer admin.SetRefusedCountCap(10)()
	a, ctx := seedCapInbox(t, 10, map[int]bool{1: true, 10: true})
	in, err := a.InspectInbox(ctx, ep(t, "box"), admin.InspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if in.RefusedCapped || in.Malformed != 2 || in.Refused != 10 || len(in.Messages) != 10 {
		t.Fatalf("capped %v malformed %d refused %d rows %d, want false 2 10 10", in.RefusedCapped, in.Malformed, in.Refused, len(in.Messages))
	}
}

// gapInbox creates a plain inbox stream for o.dev.box that allows deleting messages (the provisioned one denies it),
// so a test can leave gaps in the sequence numbers. It publishes n messages, those in bad with an unparseable sender
// header, and deletes every sequence for which keep is false.
func gapInbox(t *testing.T, n int, bad map[int]bool, keep func(int) bool) (*admin.Admin, context.Context) {
	t.Helper()
	_, a, js := setup(t)
	ctx := context.Background()
	box := ep(t, "box")
	s, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: box.InboxStream(), Subjects: []string{box.MailSubject()}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		m := &nats.Msg{Subject: box.MailSubject(), Data: []byte("x"), Header: nats.Header{}}
		if bad[i] {
			m.Header.Set(sap.HeaderName, "{not json")
		}
		if _, err := js.PublishMsg(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= n; i++ {
		if !keep(i) {
			if err := s.DeleteMsg(ctx, uint64(i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return a, ctx
}

// The cap is on stored messages, not sequence numbers: fewer stored messages than the cap, with gaps that span more
// sequences than the cap, are all counted and the count is not capped.
func TestInspectRefusedCapCountsStoredMessagesNotSequences(t *testing.T) {
	defer admin.SetRefusedCountCap(10)()

	a, ctx := gapInbox(t, 41, map[int]bool{1: true, 39: true, 41: true}, func(i int) bool { return i == 1 || i >= 39 })
	in, err := a.InspectInbox(ctx, ep(t, "box"), admin.InspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if in.RefusedCapped || in.Malformed != 3 || in.Refused != 4 || len(in.Messages) != 3 {
		t.Fatalf("capped %v malformed %d refused %d rows %d, want false 3 4 3", in.RefusedCapped, in.Malformed, in.Refused, len(in.Messages))
	}
}

// More stored messages than the cap, with gaps: the counts cover exactly the newest cap stored messages.
func TestInspectRefusedCapWithGaps(t *testing.T) {
	defer admin.SetRefusedCountCap(10)()
	keep := map[int]bool{1: true, 2: true, 3: true, 4: true, 5: true, 58: true, 59: true, 60: true, 62: true, 63: true, 64: true, 70: true}
	bad := map[int]bool{1: true, 3: true, 60: true, 62: true, 70: true}
	a, ctx := gapInbox(t, 70, bad, func(i int) bool { return keep[i] })
	// 12 stored; the newest 10 are 3, 4, 5, 58, 59, 60, 62, 63, 64, 70, of which 3, 60, 62 and 70 are malformed
	in, err := a.InspectInbox(ctx, ep(t, "box"), admin.InspectOptions{From: 1, To: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !in.RefusedCapped || in.Malformed != 4 || in.Refused != 10 {
		t.Fatalf("capped %v malformed %d refused %d, want true 4 10", in.RefusedCapped, in.Malformed, in.Refused)
	}
	if len(in.Messages) != 2 || in.Messages[0].Seq != 1 || in.Messages[1].Seq != 2 || in.Messages[0].Trust != "malformed" {
		t.Fatalf("rows %+v: want 1 (judged, not counted) and 2 oldest first", in.Messages)
	}
}

// A huge gap between stored messages costs reads only for the stored ones: the gap sequences are never requested.
func TestInspectLargeGapReadsOnlyStoredMessages(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	box := ep(t, "box")
	filler := box.MailSubject() + ".filler"
	s, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: box.InboxStream(), Subjects: []string{box.MailSubject(), filler}})
	if err != nil {
		t.Fatal(err)
	}
	pub := func(subj string) {
		if _, err := js.PublishMsg(ctx, &nats.Msg{Subject: subj, Data: []byte("x")}); err != nil {
			t.Fatal(err)
		}
	}
	pub(box.MailSubject())
	pub(box.MailSubject())
	const gap = 20000
	for i := 0; i < gap; i++ {
		if _, err := js.PublishMsgAsync(&nats.Msg{Subject: filler, Data: []byte("x")}); err != nil {
			t.Fatal(err)
		}
		// wait for each batch so a slow runner never reaches the client's outstanding-publish limit ("stalled")
		if i%200 == 199 {
			<-js.PublishAsyncComplete()
		}
	}
	<-js.PublishAsyncComplete()
	if err := s.Purge(ctx, jetstream.WithPurgeSubject(filler)); err != nil {
		t.Fatal(err)
	}
	pub(box.MailSubject())

	var reads atomic.Int64
	defer admin.SetInspectReadHook(func(uint64) { reads.Add(1) })()
	// the listed rows are the newest sequences, here only the newest message
	for _, limit := range []int{10, 2} { // the stored messages fit under the refused-count cap, and exceed it
		reads.Store(0)
		restore := admin.SetRefusedCountCap(limit)
		in, err := a.InspectInbox(ctx, box, admin.InspectOptions{Limit: 10})
		restore()
		if err != nil {
			t.Fatal(err)
		}
		if in.Stream.Messages != 3 || len(in.Messages) != 1 || in.Refused != min(limit, 3) || reads.Load() != int64(min(limit, 3)) {
			t.Fatalf("cap %d: %d stored, %d rows, refused %d, %d reads, want 3 1 %d %d", limit, in.Stream.Messages, len(in.Messages), in.Refused, reads.Load(), min(limit, 3), min(limit, 3))
		}
	}
}

// A message that hides headers is one refused row, with the server's number, time and size, and the listing goes on.
func TestInspectHiddenHeaders(t *testing.T) {
	e, a, _ := setup(t)
	ctx, box := context.Background(), ep(t, "box")
	creds, user := e.Mint(t, box)
	if _, err := a.Provision(ctx, box, user, e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	nc := e.RawHeaderConn(t, creds, box.Flat())
	four := "\r\nNats-Stream: " + box.InboxStream() + "\r\nNats-Subject: " + box.MailSubject() + "\r\nNats-Sequence: 777\r\nNats-Time-Stamp: 2020-01-01T00:00:00Z"
	tails := []string{"\r\n\r\nZz: y", "\r\nnocolon", four + "\r\n\r\nZz: y", "\r\nZz: y"}
	for _, tail := range tails {
		m := &nats.Msg{Subject: box.MailSubject(), Data: []byte("12345"), Header: nats.Header{"X": {"y" + testenv.RawHeader(tail)}}}
		if _, err := nc.RequestMsg(m, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	in, err := a.InspectInbox(ctx, box, admin.InspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Messages) != len(tails) || in.Malformed != len(tails)-1 || in.Refused != len(tails) {
		t.Fatalf("%d rows, malformed %d, refused %d", len(in.Messages), in.Malformed, in.Refused)
	}
	for i, m := range in.Messages {
		if m.Seq != uint64(i+1) || time.Since(m.StoredAt) > time.Minute || m.Size != 5 || (m.Trust == "malformed") != (i < len(tails)-1) || m.Sender != "?" {
			t.Errorf("row %d: %+v", i, m)
		}
	}
}
