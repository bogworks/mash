package endpoint

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/store"
)

// Issue 3089: serve reads the stored copies of the messages it was delivered together, and still judges, shows and
// acknowledges them one after the other in the order of delivery.

// heldReads is a beforeCheck that keeps each read until it is released.
type heldReads struct {
	mu                    sync.Mutex
	gates                 map[uint64]chan struct{}
	started, running, max int
	deaf                  uint64 // a read that does not end with serve's context, only with its release
}

func (h *heldReads) gate(seq uint64) chan struct{} {
	if h.gates == nil {
		h.gates = map[uint64]chan struct{}{}
	}
	if h.gates[seq] == nil {
		h.gates[seq] = make(chan struct{})
	}
	return h.gates[seq]
}

func (h *heldReads) hook(ctx context.Context, seq uint64) error {
	h.mu.Lock()
	gate := h.gate(seq)
	h.started++
	h.running++
	h.max = max(h.max, h.running)
	h.mu.Unlock()
	defer func() { h.mu.Lock(); h.running--; h.mu.Unlock() }()
	stopped := ctx.Done()
	if seq == h.deaf {
		stopped = nil
	}
	select {
	case <-gate:
		return ctx.Err()
	case <-stopped:
		return ctx.Err()
	}
}

func (h *heldReads) release(from, to uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for seq := from; seq <= to; seq++ {
		close(h.gate(seq))
	}
}

func (h *heldReads) counts() (started, running, most int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.started, h.running, h.max
}

// serveChecking sends n messages to "a" and then serves it with hook before each read of a stored copy.
func serveChecking(t *testing.T, f *fixture, n int, hook func(context.Context, uint64) error) (*Endpoint, *events, func()) {
	t.Helper()
	snd := f.client(t, "snd")
	for i := 1; i <= n; i++ {
		if _, err := snd.Send(context.Background(), tdot("a"), fmt.Sprintf("m-%02d", i), 0); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	ep, err := Open(ctx, f.cfgState("a", t.TempDir(), false))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	ep.beforeCheck = hook
	ev := &events{ran: make(chan struct{})}
	go func() { ev.runErr = ep.Run(ctx, ev.deliver); close(ev.ran) }()
	stop := sync.OnceFunc(func() { cancel(); <-ev.ran; ep.Close() })
	t.Cleanup(stop)
	return ep, ev, stop
}

func untilHeld(t *testing.T, h *heldReads) {
	t.Helper()
	until(t, "the reads are in flight", func() bool { _, running, _ := h.counts(); return running == checksAtOnce })
}

func wantUntouched(t *testing.T, ep *Endpoint, ev *events, n int) {
	t.Helper()
	if got := ev.all(); len(got) != 0 {
		t.Fatalf("shown before its check: %q", got)
	}
	if floor, pending, ackPending := consumerState(t, ep, "a"); floor != 0 || pending+ackPending != n {
		t.Fatalf("ack floor %d, pending %d, ack pending %d: mail was acknowledged", floor, pending, ackPending)
	}
}

func TestCheckReadsOverlapAndAreUsedInOrder(t *testing.T) {
	f := newFixture(t, "a", "snd")
	const n = checksAtOnce + 4
	h := &heldReads{}
	ep, ev, _ := serveChecking(t, f, n, h.hook)
	untilHeld(t, h)
	h.release(2, checksAtOnce) // every read but the first one's returns
	until(t, "the later reads have returned", func() bool { _, running, _ := h.counts(); return running == 1 })
	time.Sleep(300 * time.Millisecond) // nothing may happen: there is no event to wait for
	if started, _, _ := h.counts(); started != checksAtOnce {
		t.Fatalf("%d reads started while the first message waits, want %d", started, checksAtOnce)
	}
	wantUntouched(t, ep, ev, n)

	h.release(checksAtOnce+1, n)
	h.release(1, 1)
	until(t, "all are acknowledged", func() bool { return unread(t, ep) == 0 })
	all := strings.Join(ev.all(), "\n")
	last := -1
	for i := 1; i <= n; i++ {
		body := fmt.Sprintf("m-%02d", i)
		at := strings.Index(all, body)
		if at <= last {
			t.Fatalf("%s is missing or out of order in %q", body, all)
		}
		last = at
	}
	if _, _, most := h.counts(); most != checksAtOnce {
		t.Fatalf("most reads at once %d, want %d", most, checksAtOnce)
	}
}

func TestCheckReadThatFailsNeitherDeliversNorRefuses(t *testing.T) {
	f := newFixture(t, "a", "snd")
	var mu sync.Mutex
	reads := 0
	again := make(chan struct{})
	ep, ev, _ := serveChecking(t, f, 3, func(ctx context.Context, seq uint64) error {
		if seq != 2 {
			return nil
		}
		mu.Lock()
		reads++
		first := reads == 1
		mu.Unlock()
		if first {
			return errors.New("simulated failed read")
		}
		select { // the second read waits: until then the message is neither shown nor acknowledged
		case <-again:
		case <-ctx.Done():
		}
		return ctx.Err()
	})
	shown := func() string { return strings.Join(ev.all(), "\n") }
	until(t, "the others are shown", func() bool { return strings.Contains(shown(), "m-03") })
	until(t, "the message comes again", func() bool { mu.Lock(); defer mu.Unlock(); return reads == 2 })
	if strings.Contains(shown(), "m-02") || unread(t, ep) == 0 || RefusedCount(ep.cfg) != 0 {
		t.Fatalf("after the failed read: shown %q, unread %d, refused %d", shown(), unread(t, ep), RefusedCount(ep.cfg))
	}
	close(again)
	until(t, "all are acknowledged", func() bool { return unread(t, ep) == 0 })
	if c := strings.Count(shown(), "m-02"); c != 1 {
		t.Fatalf("m-02 shown %d times", c)
	}
}

// wantNextShows serves "a" again and waits until nothing is unread: m-from to m-n of the n messages sent are each shown
// exactly once, and those before m-from are not shown again.
func wantNextShows(t *testing.T, f *fixture, from, n int) {
	t.Helper()
	next, ev, stop := serveChecking(t, f, 0, nil)
	until(t, "the next holder has it all", func() bool { return unread(t, next) == 0 })
	stop()
	wantShownOnce(t, ev, from, n, n)
}

// wantShownOnce fails unless, of the n messages sent, ev shows m-from to m-to exactly once each and no other.
func wantShownOnce(t *testing.T, ev *events, from, to, n int) {
	t.Helper()
	all := strings.Join(ev.all(), "\n")
	for i := 1; i <= n; i++ {
		want := 0
		if i >= from && i <= to {
			want = 1
		}
		if got := strings.Count(all, fmt.Sprintf("m-%02d", i)); got != want {
			t.Fatalf("m-%02d shown %d times, want %d: %q", i, got, want, all)
		}
	}
}

// A serve that stops has shown and acknowledged nothing it had not judged, whether the reads of those messages were
// still running or had returned, and the next one shows each of them once.
func TestCheckReadsInFlightAtStop(t *testing.T) {
	for _, returned := range []bool{false, true} {
		t.Run(fmt.Sprintf("returned=%v", returned), func(t *testing.T) {
			f := newFixture(t, "a", "snd")
			const n = checksAtOnce + 4
			h := &heldReads{}
			if returned {
				h.deaf = 1 // the first message stays unjudged until serve has stopped, so the later ones do too
			}
			_, ev, stop := serveChecking(t, f, n, h.hook)
			untilHeld(t, h)
			if returned {
				h.release(2, checksAtOnce)
				until(t, "the later reads have returned", func() bool { _, running, _ := h.counts(); return running == 1 })
				time.Sleep(300 * time.Millisecond) // for the reads of the stored copies behind the hook: no event to wait for
			}
			start := time.Now()
			ep2 := f.client(t, "a") // reads the consumer after ep has closed
			stop()                  // with a deaf read, returns when its own wait for the judge runs out
			if took := time.Since(start); !returned && took > 4*time.Second {
				t.Fatalf("stop took %s", took)
			}
			if returned {
				h.release(1, 1)
			}
			until(t, "the reads have ended", func() bool { _, running, _ := h.counts(); return running == 0 })
			wantUntouched(t, ep2, ev, n)

			// The stopped serve left the messages unacknowledged: they come again after the consumer's AckWait, here 1 s.
			cc := store.ConsumerConfig()
			cc.AckWait = time.Second
			if _, err := adminJS(t, f).UpdateConsumer(context.Background(), taddr("a").InboxStream(), cc); err != nil {
				t.Fatal(err)
			}
			wantNextShows(t, f, 1, n)
		})
	}
}

// A serve that loses its lease shows and acknowledges nothing more, also when it has shown part of what it was
// delivered and the reads of the rest have returned; the next holder shows each of the rest once.
func TestCheckReadsInFlightAtLeaseLoss(t *testing.T) {
	for _, judged := range []int{0, 5} {
		t.Run(fmt.Sprintf("judged=%d", judged), func(t *testing.T) {
			f := newFixture(t, "a", "snd")
			const n = checksAtOnce + 4
			h := &heldReads{}
			ep, ev, stop := serveChecking(t, f, n, h.hook)
			untilHeld(t, h)
			held := uint64(judged + 1) // the message being judged when the lease is lost
			if judged > 0 {
				h.release(1, held-1)
				until(t, "the first are acknowledged", func() bool { return unread(t, ep) == uint64(n-judged) })
				h.release(held+1, n)
				until(t, "the other reads have returned", func() bool {
					started, running, _ := h.counts()
					return started == n && running == 1
				})
			}
			ep.confirmMu.Lock()
			lose := ep.loseOwn
			ep.confirmMu.Unlock()
			lose(&LeaseLostError{Key: ep.key})
			start := time.Now()
			h.release(held, held) // only the message being judged needs its read; the others are nak'd without theirs
			select {
			case <-ev.ran:
			case <-time.After(waitBound):
				t.Fatal("serve did not end")
			}
			if took := time.Since(start); took > 4*time.Second {
				t.Fatalf("serve took %s to end", took)
			}
			until(t, "the reads have ended", func() bool { _, running, _ := h.counts(); return running == 0 })
			wantShownOnce(t, ev, 1, judged, n)
			if floor, pending, ackPending := consumerState(t, ep, "a"); floor != uint64(judged) || pending+ackPending != n-judged {
				t.Fatalf("ack floor %d, pending %d, ack pending %d: mail was acknowledged without the lease", floor, pending, ackPending)
			}
			stop()
			// Nak'd, so the next holder gets the rest well before the consumer's AckWait of 30 s (waitBound is below it).
			wantNextShows(t, f, judged+1, n)
		})
	}
}
