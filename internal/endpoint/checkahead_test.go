package endpoint

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// Issue 3089: serve reads the stored copies of the messages it was delivered together, and still judges, shows and
// acknowledges them one after the other in the order of delivery.

// heldReads is a beforeCheck that keeps each read until it is released.
type heldReads struct {
	mu                    sync.Mutex
	gates                 map[uint64]chan struct{}
	started, running, max int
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
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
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

func TestCheckReadsInFlightAtStop(t *testing.T) {
	f := newFixture(t, "a", "snd")
	const n = checksAtOnce + 4
	h := &heldReads{}
	_, ev, stop := serveChecking(t, f, n, h.hook)
	untilHeld(t, h)
	start := time.Now()
	ep2 := f.client(t, "a") // reads the consumer after ep has closed
	stop()
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("stop took %s", took)
	}
	until(t, "the reads have ended", func() bool { _, running, _ := h.counts(); return running == 0 })
	wantUntouched(t, ep2, ev, n)
}

func TestCheckReadsInFlightAtLeaseLoss(t *testing.T) {
	f := newFixture(t, "a", "snd")
	const n = checksAtOnce + 4
	h := &heldReads{}
	ep, ev, stop := serveChecking(t, f, n, h.hook)
	untilHeld(t, h)
	ep.confirmMu.Lock()
	lose := ep.loseOwn
	ep.confirmMu.Unlock()
	lose(&LeaseLostError{Key: ep.key})
	start := time.Now()
	h.release(1, 1) // only the message being judged needs its read; the others are nak'd without theirs
	select {
	case <-ev.ran:
	case <-time.After(waitBound):
		t.Fatal("serve did not end")
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("serve took %s to end", took)
	}
	until(t, "the reads have ended", func() bool { _, running, _ := h.counts(); return running == 0 })
	stop()
	if got := ev.all(); len(got) != 0 {
		t.Fatalf("shown without the lease: %q", got)
	}
	// Nak'd, so the next holder gets all of it well before the consumer's AckWait of 30 s (waitBound is below it).
	next, ev2, _ := serveChecking(t, f, 0, nil)
	until(t, "the next holder has it all", func() bool { return unread(t, next) == 0 })
	all := strings.Join(ev2.all(), "\n")
	for i := 1; i <= n; i++ {
		if !strings.Contains(all, fmt.Sprintf("m-%02d", i)) {
			t.Fatalf("m-%02d not shown by the next holder: %q", i, all)
		}
	}
}
