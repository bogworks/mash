package endpoint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/spool"
)

// Paths of held mail that no other test runs: what is nak'd, kept or retried, and in which order.

// dispMsg writes each disposition of one delivery to a log its messages share.
type dispMsg struct {
	jetstream.Msg
	name string
	log  *[]string
}

func (m dispMsg) note(s string)                      { *m.log = append(*m.log, m.name+" "+s) }
func (m dispMsg) Ack() error                         { m.note("ack"); return nil }
func (m dispMsg) DoubleAck(context.Context) error    { m.note("doubleack"); return nil }
func (m dispMsg) Nak() error                         { m.note("nak"); return nil }
func (m dispMsg) InProgress() error                  { m.note("progress"); return nil }
func (m dispMsg) NakWithDelay(d time.Duration) error { m.note("nak " + d.String()); return nil }

func dispPending(seq uint64, log *[]string) delivery.Pending {
	return delivery.Pending{Mail: gMail(seq, "x"), Msg: dispMsg{name: fmt.Sprint(seq), log: log}, Key: fmt.Sprintf("u\x00n%d", seq)}
}

// blockFile makes name in the spool a directory that is not empty, so it can be neither replaced nor removed.
func blockFile(t *testing.T, sp spool.Spool, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(sp.Dir, name, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestSpoolBatchWithoutTheLeaseNaksAndHoldsNothing(t *testing.T) {
	e, sp := gEndpoint(t)
	e.waking.start(0, 0, true, nil)
	e.waking.add(spool.Ref{Seq: 5}, true)
	e.leaseGone.Store(true)
	var log []string
	h, seen := gHeld(), newSeenSet(0)
	e.spoolBatch(nil, []delivery.Pending{dispPending(5, &log)}, h, seen)
	if !reflect.DeepEqual(log, []string{"5 nak 1s"}) {
		t.Fatalf("dispositions %q", log)
	}
	if n, _ := e.waking.snapshot(); n != 0 || len(h.Msgs) != 0 || gSeen(seen) != 0 || gSpoolHas(sp, 5) {
		t.Fatalf("waking %d, held %d, seen %d, spooled %v", n, len(h.Msgs), gSeen(seen), gSpoolHas(sp, 5))
	}
}

// A message the spool will not take is nak'd twice, then delivered by the channel and acked; a no-channel endpoint
// leaves it in the inbox instead. Each redelivery takes the deliver loop's steps, so a message the spool refused must
// not be in the seen set, or it would be dropped as a duplicate; it is there once delivered or spooled.
func TestSpoolWriteFailureRetriesThenFallsBackOrHolds(t *testing.T) {
	for _, noChannel := range []bool{false, true} {
		t.Run(fmt.Sprint("noChannel=", noChannel), func(t *testing.T) {
			e, sp := gEndpoint(t)
			if noChannel {
				e.Delivery().NoChannel()
			}
			blockFile(t, sp, "5.json")
			var log []string
			deliver := func(string, map[string]string) error { log = append(log, "channel"); return nil }
			h, seen := gHeld(), newSeenSet(0)
			h.Seen = seen
			p := dispPending(5, &log)
			redeliver := func() {
				if show := e.Delivery().AckShownBefore(e.dedupe([]delivery.Pending{p}, seen, h)); len(show) > 0 {
					e.spoolBatch(deliver, show, h, seen)
				}
			}
			for try := 1; try <= delivery.SpoolTries; try++ {
				redeliver()
				if byChannel := try == delivery.SpoolTries && !noChannel; seen.dup(p) != byChannel {
					t.Fatalf("try %d: seen %v, want %v", try, seen.dup(p), byChannel)
				}
			}
			want := []string{"5 nak 500ms", "5 nak 500ms", "channel", "5 ack"}
			if noChannel {
				want = []string{"5 nak 500ms", "5 nak 500ms", "5 nak " + delivery.SpoolFullDelay.String()}
			}
			if !reflect.DeepEqual(log, want) {
				t.Fatalf("dispositions %q, want %q", log, want)
			}
			if len(h.Msgs) != 0 || len(h.Fails) != 0 || !h.Failed {
				t.Fatalf("held %d, fails %v, failed %v", len(h.Msgs), h.Fails, h.Failed)
			}
			if !noChannel {
				return
			}
			if err := os.RemoveAll(filepath.Join(sp.Dir, "5.json")); err != nil {
				t.Fatal(err)
			}
			redeliver()
			if len(h.Msgs) != 1 || !gSpoolHas(sp, 5) || !seen.dup(p) || !reflect.DeepEqual(log, want) {
				t.Fatalf("once the spool takes it: held %d, spooled %v, seen %v, dispositions %q",
					len(h.Msgs), gSpoolHas(sp, 5), seen.dup(p), log)
			}
		})
	}
}

// A wake that cannot be written leaves no mark of a wake, so the next pass rings again.
func TestFailedWakeIsRetried(t *testing.T) {
	e, _ := gEndpoint(t)
	var log []string
	h, seen := gHeld(), newSeenSet(0)
	p := dispPending(5, &log)
	p.Mail.Urgent = true
	e.spoolBatch(nil, []delivery.Pending{p}, h, seen)
	calls := 0
	deliver := func(string, map[string]string) error {
		calls++
		if calls == 1 {
			return errors.New("closed")
		}
		return nil
	}
	e.Delivery().SettleHeld(deliver, h)
	if calls != 1 || len(h.Rung) != 0 || h.Wakes != 0 || !h.WakeAt.IsZero() || !e.delivery.LastWake.IsZero() {
		t.Fatalf("after the failed wake: calls %d, rung %v, wakes %d", calls, h.Rung, h.Wakes)
	}
	e.Delivery().SettleHeld(deliver, h)
	if calls != 2 || !h.Rung[spool.Ref{Seq: 5}] || h.Wakes != 1 || e.delivery.LastWake.IsZero() {
		t.Fatalf("after the retry: calls %d, rung %v, wakes %d", calls, h.Rung, h.Wakes)
	}
}

// On a lost lease a held message is kept, unsettled, while the spool cannot be locked or its file cannot be removed.
func TestDropHeldKeepsWhatItCannotTakeFromTheSpool(t *testing.T) {
	e, sp := gEndpoint(t)
	var log []string
	h, seen := gHeld(), newSeenSet(0)
	h.Seen = seen
	e.spoolBatch(nil, []delivery.Pending{dispPending(5, &log)}, h, seen)
	e.leaseGone.Store(true)

	unlock, err := sp.Lock()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.Ctx = ctx
	e.Delivery().DropHeld(h)
	unlock()
	if len(log) != 0 || len(h.Msgs) != 1 {
		t.Fatalf("spool locked: dispositions %q, held %d", log, len(h.Msgs))
	}

	h.Ctx = nil
	if err := os.Remove(filepath.Join(sp.Dir, "5.json")); err != nil {
		t.Fatal(err)
	}
	blockFile(t, sp, "5.json")
	e.Delivery().DropHeld(h)
	if len(log) != 0 || len(h.Msgs) != 1 || gSeen(seen) != 1 {
		t.Fatalf("file in the way: dispositions %q, held %d, seen %d", log, len(h.Msgs), gSeen(seen))
	}
}

// The end of the deliver loop: with the lease lost the gathered batch, then the queue, then the held mail are nak'd and
// nothing is acked; with the lease held nothing is settled.
func TestReleaseOnQuitNaksBatchQueueThenHeld(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint("lost=", lost), func(t *testing.T) {
			e, sp := gEndpoint(t)
			var log []string
			h, seen := gHeld(), newSeenSet(0)
			h.Seen = seen
			e.spoolBatch(nil, []delivery.Pending{dispPending(5, &log)}, h, seen)
			queue := make(chan delivery.Pending, 2)
			queue <- dispPending(7, &log)
			queue <- dispPending(8, &log)
			e.leaseGone.Store(lost)
			e.Delivery().ReleaseOnQuit(h, []delivery.Pending{dispPending(6, &log)}, queue)
			var want []string
			held, queued := 1, 2
			if lost {
				want, held, queued = []string{"6 nak", "7 nak", "8 nak", "5 nak"}, 0, 0
			}
			if !reflect.DeepEqual(log, want) || len(h.Msgs) != held || len(queue) != queued || gSpoolHas(sp, 5) == lost {
				t.Fatalf("dispositions %q, held %d, queued %d, spooled %v", log, len(h.Msgs), len(queue), gSpoolHas(sp, 5))
			}
		})
	}
}
