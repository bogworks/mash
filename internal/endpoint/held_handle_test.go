package endpoint

import (
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/spool"
)

// hdrMsg is an ackCounter with a stored subject and headers, which counts delayed naks apart from naks.
type hdrMsg struct {
	ackCounter
	delayed int
}

func (m *hdrMsg) NakWithDelay(time.Duration) error { m.delayed++; return nil }

func (*hdrMsg) Subject() string      { return "s.u.b" }
func (*hdrMsg) Headers() nats.Header { return nats.Header{"K": {"value", "v2"}} }

// hdrMsgWire is what hdrMsg's subject and headers count: each header value as "k: v\r\n".
const hdrMsgWire = len("s.u.b") + len("K: value\r\n") + len("K: v2\r\n")

// A redelivery of held mail replaces the handle: the keep-alive and, on a lost lease, the nak go to the newest one and
// nothing is acked. The held byte counts, stored subject and headers included, return to zero.
func TestHeldRedeliveryHandleTakesKeepAliveAndLeaseLossNak(t *testing.T) {
	e, _ := gEndpoint(t)
	h, seen := gHeld(), newSeenSet(0)
	h.Seen = seen
	first, second, third := &hdrMsg{}, &hdrMsg{}, &hdrMsg{}
	mail := gMail(5, "five")
	ref := spool.Ref{Seq: 5}

	e.spoolBatch(nil, []delivery.Pending{gPending(first, mail)}, h, seen)
	if want := len("five") + hdrMsgWire; h.Stored != want || h.Bytes != len("five") {
		t.Fatalf("held: stored %d, bytes %d, want %d and %d", h.Stored, h.Bytes, want, len("five"))
	}
	if got := e.dedupe([]delivery.Pending{gPending(second, mail)}, seen, h); len(got) != 0 {
		t.Fatalf("a redelivery of held mail shown: %d", len(got))
	}
	if gHeldMsg(h, ref.Seq) != second {
		t.Fatal("dedupe did not replace the held handle")
	}
	e.spoolBatch(nil, []delivery.Pending{gPending(third, mail)}, h, seen)
	if gHeldMsg(h, ref.Seq) != third {
		t.Fatal("spoolBatch did not replace the held handle")
	}
	e.Delivery().SettleHeld(nil, h)
	if third.progress != 1 || first.progress+second.progress != 0 {
		t.Fatalf("keep-alives: %d, %d, %d, want only the newest", first.progress, second.progress, third.progress)
	}
	e.leaseGone.Store(true)
	e.Delivery().DropHeld(h)
	if third.naks != 1 || first.naks+second.naks != 0 || first.acks+second.acks+third.acks != 0 {
		t.Fatalf("lease lost: naks %d, %d, %d, acks %d", first.naks, second.naks, third.naks, first.acks+second.acks+third.acks)
	}
	if first.delayed+second.delayed+third.delayed != 0 {
		t.Fatalf("lease lost: delayed naks %d, %d, %d, want none", first.delayed, second.delayed, third.delayed)
	}
	if len(h.Msgs) != 0 || h.Stored != 0 || h.Bytes != 0 {
		t.Fatalf("after the drop: %d held, stored %d, bytes %d", len(h.Msgs), h.Stored, h.Bytes)
	}
}
