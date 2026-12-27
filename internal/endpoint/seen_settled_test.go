package endpoint

import (
	"fmt"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/render"
)

// settledRig is a set with an ack floor the test moves, read at every look. It holds 300 keys, the last of them that of
// x (sequence 300), all stored at t0.
type settledRig struct {
	s     *seenSet
	floor uint64
	known bool
	calls int
	t0    time.Time
	x     delivery.Pending
}

func newSettledRig() *settledRig {
	g := &settledRig{s: newSeenSet(2 * time.Minute), known: true, t0: time.Unix(100000, 0)}
	g.s.pruneEvery = 0
	g.s.ackFloors = map[string]func() (uint64, bool){"": func() (uint64, bool) { g.calls++; return g.floor, g.known }}
	for i := 1; i < 300; i++ {
		g.s.Mark(g.mail(fmt.Sprint("k", i), uint64(i), 0))
	}
	g.x = g.mail("x", 300, 0)
	g.s.Mark(g.x)
	return g
}

// mail is mail of the key, stored and signed d after t0.
func (g *settledRig) mail(key string, seq uint64, d time.Duration) delivery.Pending {
	at := g.t0.Add(d)
	return delivery.Pending{Key: key, Ts: at.Format(time.RFC3339Nano), Mail: render.Mail{Seq: seq, At: at}}
}

// copyOfX is the signed bytes of x stored again, a minute after it.
func (g *settledRig) copyOfX() delivery.Pending {
	p := g.x
	p.Mail.Seq, p.Mail.At = 301, g.t0.Add(time.Minute)
	return p
}

// A copy still to come is dropped, however much younger the mail shown before it is.
func TestSeenKeyKeptWhileItsCopyMayCome(t *testing.T) {
	g := newSettledRig()
	g.floor = 300 // the copy, at 301, is not acknowledged
	g.s.Mark(g.mail("young", 400, time.Hour))
	if !g.s.dup(g.copyOfX()) {
		t.Fatal("the copy is shown as new")
	}
}

// Once the floor has passed the copy and the young mail, the key is forgotten at the next look, also when the shown
// sequences were pruned at the same one.
func TestSeenKeyForgottenOnceSettled(t *testing.T) {
	for _, pruneAt := range []int{seqPruneAt, 1} {
		g := newSettledRig()
		g.s.pruneAt = pruneAt
		g.floor = 300
		g.s.Mark(g.mail("young", 400, time.Hour))
		if n := len(g.s.m); n != 301 {
			t.Fatalf("pruneAt %d: %d keys before the floor passed, want 301", pruneAt, n)
		}
		g.floor = 400
		g.s.Mark(g.mail("next", 401, time.Hour+time.Second))
		if _, ok := g.s.m["x"]; ok || len(g.s.m) != 2 {
			t.Fatalf("pruneAt %d: %d keys, x kept %v; want the young two only", pruneAt, len(g.s.m), ok)
		}
	}
}

// With no floor, or none that has passed a shown mail, no key is forgotten.
func TestSeenNoKeyForgottenWithoutAckFloor(t *testing.T) {
	for _, known := range []bool{false, true} {
		g := newSettledRig()
		g.known = known // the floor stays 0
		g.s.Mark(g.mail("young", 400, 24*time.Hour))
		if n := len(g.s.m); n != 301 || !g.s.dup(g.copyOfX()) {
			t.Fatalf("floor known %v: %d keys, want all 301 and the copy dropped", known, n)
		}
	}
}

// The keys and the shown sequences share one read of the floor per interval; few keys alone ask for none.
func TestSeenAckFloorReadOnceForKeysAndSequences(t *testing.T) {
	for _, c := range []struct{ keys, pruneAt, want int }{{256, seqPruneAt, 0}, {300, seqPruneAt, 1}, {300, 4, 1}} {
		s := newSeenSet(2 * time.Minute)
		s.pruneAt, s.pruneEvery = c.pruneAt, time.Hour
		calls := 0
		s.ackFloors = map[string]func() (uint64, bool){"": func() (uint64, bool) { calls++; return 1, true }}
		for i := 1; i <= c.keys; i++ {
			s.Mark(delivery.Pending{Key: fmt.Sprint("k", i), Mail: render.Mail{Seq: uint64(i), At: time.Unix(100000, 0)}})
		}
		if calls != c.want {
			t.Fatalf("%d keys, pruneAt %d: ack floor read %d times, want %d", c.keys, c.pruneAt, calls, c.want)
		}
	}
}
