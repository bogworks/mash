package endpoint

import (
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/spool"
)

// The one place numbering_golden_test.go touches the key type of the held map, the spool, the seen set and the
// waking tracker: with (stream, sequence) keys it builds primary-stream refs.

func gHeld() *delivery.Held {
	return &delivery.Held{Msgs: map[spool.Ref]delivery.Pending{}, At: map[spool.Ref]time.Time{}, Rung: map[spool.Ref]bool{}, Fails: map[spool.Ref]int{}}
}
func gHeldHas(h *delivery.Held, seq uint64) bool { _, ok := h.Msgs[spool.Ref{Seq: seq}]; return ok }
func gHeldMsg(h *delivery.Held, seq uint64) delivery.Handle {
	return h.Msgs[spool.Ref{Seq: seq}].Msg
}
func gDrain(t *testing.T, s spool.Spool, seqs ...uint64) {
	t.Helper()
	for _, q := range seqs {
		if err := s.Drained(spool.Ref{Seq: q}); err != nil {
			t.Fatal(err)
		}
	}
}
func gSpoolHas(s spool.Spool, seq uint64) bool { return s.Has(spool.Ref{Seq: seq}) }
func gSpoolDrained(s spool.Spool, seq uint64) bool {
	return s.IsDrained(spool.Ref{Seq: seq})
}
func gSeen(s *seenSet) int                          { return len(s.seqs) }
func gAdd(w *wakingTracker, seq uint64, wakes bool) { w.add(spool.Ref{Seq: seq}, wakes) }
func gDone(w *wakingTracker, seq uint64)            { w.Done(spool.Ref{Seq: seq}) }
func gListedW(w *wakingTracker, seq uint64)         { w.Listed(spool.Ref{Seq: seq}) }
func gReceived(w *wakingTracker, seq uint64)        { w.received(spool.Ref{Seq: seq}) }

func gPending(m jetstream.Msg, mail render.Mail) delivery.Pending {
	return delivery.Pending{Msg: m, Wire: delivery.WireSize(m.Subject(), m.Headers()), Mail: mail}
}
