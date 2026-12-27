package endpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/spool"
)

// Codex H1 on #363: after a same-session takeover the earlier serve must not deliver or ack in the window before its
// watch of the lease notices. The ack-time fence reads the lease key live; the new serve waits a grace before it pulls.

// setLiveGet replaces the fence's direct read of the lease key, safely against the goroutines that make it.
func setLiveGet(ep *Endpoint, fn func(ctx context.Context, key string) (jetstream.KeyValueEntry, error)) {
	ep.live.mu.Lock()
	ep.live.liveGetSet(fn)
	ep.live.mu.Unlock()
}

func (l *liveLease) liveGetSet(fn func(ctx context.Context, key string) (jetstream.KeyValueEntry, error)) {
	l.get = fn
	l.res = 0 // forget what was confirmed
}

func setVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// (a) With a watch that cannot notice for an hour, the earlier serve still delivers nothing and acks nothing of mail
// that arrives after the takeover, and the new serve receives each message exactly once.
func TestFenceEarlierServeDeliversAndAcksNothingBeforeItsWatchNotices(t *testing.T) {
	bigRefresh(t)
	setVar(t, &LeaseWatchEvery, time.Hour)
	setVar(t, &takeoverGrace, func() time.Duration { return 300 * time.Millisecond })
	stubHolderGone(t, func(string, string) bool { return false })
	f := newFixture(t, "a", "snd")
	f.who = ours(t)
	first, oldEv := f.run(t, "a")
	second, err := OpenSession(context.Background(), f.cfg("a"), f.who)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if first.leaseGone.Load() {
		t.Fatal("the watch must not have noticed (it polls hourly)")
	}
	snd := f.client(t, "snd")
	const n = 3
	for i := 0; i < n; i++ {
		if _, err := snd.Send(context.Background(), tdot("a"), fmt.Sprintf("m-%d", i), 0); err != nil {
			t.Fatal(err)
		}
	}
	until(t, "the earlier serve's fence marks the lease lost", func() bool { return first.leaseGone.Load() })
	time.Sleep(200 * time.Millisecond)
	if got := oldEv.all(); len(got) != 0 {
		t.Fatalf("the earlier serve delivered %q", got)
	}
	floor, pend, ackp := consumerState(t, second, "a")
	if floor != 0 || pend+ackp != n {
		t.Fatalf("ack floor %d, pending %d, ack pending %d: the earlier serve acked mail", floor, pend, ackp)
	}

	ev2 := &events{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = second.Run(ctx, ev2.deliver) }()
	until(t, "the new serve is delivered all of it", func() bool { return strings.Count(strings.Join(ev2.all(), "\n"), "m-") >= n })
	until(t, "and acks it", func() bool { return unread(t, second) == 0 })
	all := strings.Join(ev2.all(), "\n")
	for i := 0; i < n; i++ {
		if c := strings.Count(all, fmt.Sprintf("m-%d", i)); c != 1 {
			t.Fatalf("m-%d delivered %d times to the new serve", i, c)
		}
	}
}

// (a, held) The same window for mail held for a hook: a hook drains it on the earlier serve after the takeover, and the
// ack that follows is refused by the live check, not by the watch.
func TestFenceEarlierServeAckOfDrainedMailRefusedBeforeItsWatchNotices(t *testing.T) {
	bigRefresh(t)
	setVar(t, &LeaseWatchEvery, time.Hour)
	setVar(t, &takeoverGrace, func() time.Duration { return 300 * time.Millisecond })
	stubHolderGone(t, func(string, string) bool { return false })
	f := newFixture(t, "a", "snd")
	f.who = ours(t)
	first, _, sp := f.runSpooled(t, "a")
	if err := sp.Touch(); err != nil {
		t.Fatal(err)
	}
	snd := f.client(t, "snd")
	const n = 2
	for i := 0; i < n; i++ {
		if _, err := snd.Send(context.Background(), tdot("a"), fmt.Sprintf("h-%d", i), 0); err != nil {
			t.Fatal(err)
		}
	}
	until(t, "held", func() bool { return len(waiting(t, sp)) == n })
	second, err := OpenSession(context.Background(), f.cfg("a"), f.who)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if first.leaseGone.Load() {
		t.Fatal("the watch must not have noticed")
	}
	// A confirmation is reused for leaseConfirmFor: a takeover inside that window is the residual the fence leaves open.
	time.Sleep(leaseConfirmFor + 50*time.Millisecond)
	for _, w := range waiting(t, sp) { // the hook shows the mail on the old serve
		if err := sp.Drained(spool.Ref{Seq: w.Seq}); err != nil {
			t.Fatal(err)
		}
	}
	until(t, "the earlier serve's fence marks the lease lost", func() bool { return first.leaseGone.Load() })
	time.Sleep(3 * delivery.SpoolCheck)
	floor, pend, ackp := consumerState(t, second, "a")
	if floor != 0 || pend+ackp != n {
		t.Fatalf("ack floor %d, pending %d, ack pending %d: the earlier serve acked drained mail after the takeover", floor, pend, ackp)
	}
}

// (b) A read of the lease that fails or times out marks no loss, but nothing is acked or delivered on it; the mail is
// delivered and acked once the lease can be confirmed again.
func TestFenceUnconfirmedLeaseAcksNothing(t *testing.T) {
	setVar(t, &leaseConfirmTimeout, 150*time.Millisecond)
	f := newFixture(t, "a", "snd")
	ep, ev := f.run(t, "a")
	hang := func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	setLiveGet(ep, hang)
	start := time.Now()
	if ep.mayAck(delivery.Pending{}) {
		t.Fatal("acked on a lease it could not confirm")
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 2*time.Second {
		t.Fatalf("the failed check took %v, want about the timeout", d)
	}
	if ep.leaseGone.Load() {
		t.Fatal("a failed read must not mark the lease lost")
	}
	start = time.Now()
	for i := 0; i < 20; i++ { // a burst reuses the one failed check
		ep.mayAck(delivery.Pending{})
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("a burst of 20 checks took %v: not cached", d)
	}

	snd := f.client(t, "snd")
	if _, err := snd.Send(context.Background(), tdot("a"), "while unconfirmed", 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	if got := ev.all(); len(got) != 0 {
		t.Fatalf("delivered on an unconfirmed lease: %q", got)
	}
	if unread(t, ep) != 1 {
		t.Fatalf("unread %d, want 1 (not acked)", unread(t, ep))
	}
	setLiveGet(ep, nil) // reads work again
	waitText(t, ev, "while unconfirmed")
	until(t, "acked once confirmed", func() bool { return unread(t, ep) == 0 })
	if ep.leaseGone.Load() {
		t.Fatal("lease marked lost")
	}
}

// A confirmed lease costs no more than one read per leaseConfirmFor.
func TestFenceConfirmationIsReusedWithinItsWindow(t *testing.T) {
	f := newFixture(t, "a")
	ep, _ := f.run(t, "a")
	reads := 0
	setLiveGet(ep, func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
		reads++ // under live.mu
		return ep.leaseKV.Get(ctx, key)
	})
	for i := 0; i < 50; i++ {
		if !ep.mayAck(delivery.Pending{}) {
			t.Fatal("refused while holding the lease")
		}
	}
	ep.live.mu.Lock()
	n := reads
	ep.live.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d reads for one burst, want 1", n)
	}
}

// (c) A serve that took the lease from a live holder of its session consumes nothing before the grace, and does after.
func TestTakeoverGraceBeforeNewServeConsumes(t *testing.T) {
	// takeOver opens a serve and a second one that takes over from it, sends a message and runs the second.
	takeOver := func(t *testing.T, watchEvery time.Duration) (second *Endpoint, ev *events, before time.Time) {
		t.Helper()
		bigRefresh(t)
		setVar(t, &LeaseWatchEvery, watchEvery) // the grace is 2 x this
		stubHolderGone(t, func(string, string) bool { return false })
		f := newFixture(t, "a", "snd")
		f.who = ours(t)
		first, err := OpenSession(context.Background(), f.cfg("a"), f.who)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(first.Close)
		before = time.Now()
		second, err = OpenSession(context.Background(), f.cfg("a"), f.who)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(second.Close)
		snd := f.client(t, "snd")
		if _, err := snd.Send(context.Background(), tdot("a"), "after takeover", 0); err != nil {
			t.Fatal(err)
		}
		ev = &events{}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- second.Run(ctx, ev.deliver) }()
		t.Cleanup(func() {
			select {
			case err := <-done:
				t.Errorf("Run returned before the test cancelled it: %v", err)
				cancel()
			default:
				cancel()
				<-done
			}
		})
		return second, ev, before
	}
	// Two takeovers: a grace that cannot end during the test, and a short one that is waited out.
	t.Run("nothing inside the grace", func(t *testing.T) {
		second, ev, _ := takeOver(t, 30*time.Minute)
		time.Sleep(400 * time.Millisecond)
		if got := ev.all(); len(got) != 0 {
			t.Fatalf("consumed %q inside the grace", got)
		}
		// Nothing pulled and nothing acknowledged: the message still waits.
		if floor, pending, ackp := consumerState(t, second, "a"); floor != 0 || pending != 1 || ackp != 0 {
			t.Fatalf("inside the grace: ack floor %d, %d pending, %d awaiting ack; want 0, 1, 0", floor, pending, ackp)
		}
	})
	t.Run("consumed after the grace", func(t *testing.T) {
		const watchEvery = 500 * time.Millisecond
		_, ev, before := takeOver(t, watchEvery)
		waitText(t, ev, "after takeover")
		if d := time.Since(before); d < 2*watchEvery-100*time.Millisecond {
			t.Fatalf("first delivery %v after the takeover, want at least the grace %v", d, 2*watchEvery)
		}
	})
}

// (d) No grace when the lease was free or its holder dead.
func TestNoTakeoverGraceOnFreeOrDeadHolder(t *testing.T) {
	setVar(t, &LeaseWatchEvery, time.Hour) // a grace would be two hours
	f := newFixture(t, "a", "b", "snd")
	free, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	if !free.graceUntil.IsZero() {
		t.Fatalf("grace on a free lease: %v", free.graceUntil)
	}
	snd := f.client(t, "snd")
	if _, err := snd.Send(context.Background(), tdot("a"), "at once", 0); err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = free.Run(ctx, ev.deliver) }()
	defer free.Close()
	waitText(t, ev, "at once")

	host, _ := os.Hostname()
	putLease(t, f, tkey("b"), leaseValue{Instance: "dead", Host: host, Machine: needMachine(t), PID: deadPID(t), Since: "x"})
	dead, err := Open(context.Background(), f.cfg("b"))
	if err != nil {
		t.Fatal(err)
	}
	defer dead.Close()
	if !dead.graceUntil.IsZero() {
		t.Fatalf("grace on a dead holder: %v", dead.graceUntil)
	}
}

// takeoverPair opens a live same-session first endpoint and a second that takes over from it, with the grace set to
// grace; it returns both and a time taken before the second Open began, a lower bound on the takeover instant (the grace
// runs from the takeover inside Open, so a time taken after Open returned could be later than the takeover by however
// long Open went on).
func takeoverPair(t *testing.T, f *fixture, name string, grace time.Duration) (first, second *Endpoint, opened time.Time) {
	t.Helper()
	f.who = ours(t)
	bigRefresh(t)
	setVar(t, &takeoverGrace, func() time.Duration { return grace })
	stubHolderGone(t, func(string, string) bool { return false })
	first, err := OpenSession(context.Background(), f.cfg(name), f.who)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.Close)
	before := time.Now()
	second, err = OpenSession(context.Background(), f.cfg(name), f.who)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	return first, second, before
}

// AwaitTakeover returns nothing before the grace and nil after it.
func TestAwaitTakeoverWaitsOutGrace(t *testing.T) {
	f := newFixture(t, "a")
	_, second, opened := takeoverPair(t, f, "a", 400*time.Millisecond)
	if !second.TakeoverPending() {
		t.Fatal("no takeover pending")
	}
	short, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := second.AwaitTakeover(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("inside the grace: %v", err)
	}
	if err := second.AwaitTakeover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(opened); d < 400*time.Millisecond {
		t.Fatalf("returned %v after the takeover began, want at least the grace", d)
	}
}

// Time spent after the takeover, before the test looks at the clock, does not shorten the measured span: the baseline is
// taken before the takeover. (A baseline taken after Open returned fails here, by the length of the delay.)
func TestAwaitTakeoverBaselinePrecedesTakeover(t *testing.T) {
	f := newFixture(t, "a")
	_, second, before := takeoverPair(t, f, "a", 300*time.Millisecond)
	late := time.Now()
	time.Sleep(60 * time.Millisecond) // time passing between the takeover and the caller's own clock reads
	if err := second.AwaitTakeover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(before); d < 300*time.Millisecond {
		t.Fatalf("returned %v after the takeover began, want at least the grace", d)
	}
	if d := time.Since(late); d >= 300*time.Millisecond {
		t.Skipf("the late baseline also held (%v); nothing to show", d)
	}
}

// With no takeover there is nothing to wait for.
func TestAwaitTakeoverNoGrace(t *testing.T) {
	f := newFixture(t, "a")
	ep, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	if ep.TakeoverPending() {
		t.Fatal("takeover pending on a free lease")
	}
	if err := ep.AwaitTakeover(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A lease taken by a third before the grace ends is a *LeaseLostError, not nil.
func TestAwaitTakeoverLeaseLost(t *testing.T) {
	f := newFixture(t, "a")
	_, second, _ := takeoverPair(t, f, "a", 400*time.Millisecond)
	putLease(t, f, tkey("a"), leaseValue{Instance: "third", Host: "elsewhere", PID: "1", Since: "x"})
	err := second.AwaitTakeover(context.Background())
	var lost *LeaseLostError
	if !errors.As(err, &lost) {
		t.Fatalf("got %v, want a LeaseLostError", err)
	}
}

// The sequence serve.go follows after a takeover: the SAP service is registered after AwaitTakeover, so a live prompt
// sent inside the grace has no responder and one sent after it reaches onPrompt. A host slow enough to send the early
// prompt after the grace has tested nothing: that attempt is run again on a fresh pair.
func TestPromptDuringTakeoverGraceNotDelivered(t *testing.T) {
	const attempts = 5
	for i := 1; i <= attempts; i++ {
		tested := false
		if !t.Run(fmt.Sprintf("attempt %d", i), func(t *testing.T) { tested = promptDuringGrace(t) }) || tested {
			return
		}
	}
	t.Fatalf("the grace was not tested: the early prompt was sent too late in all %d attempts", attempts)
}

// promptDuringGrace takes over once and sends a prompt early and one late. It reports whether the early one was sent
// soon enough to be held to the grace.
func promptDuringGrace(t *testing.T) (tested bool) {
	t.Helper()
	const grace = 600 * time.Millisecond
	f := newFixture(t, "a", "snd")
	// Opened before the takeover: on a loaded host opening it can take longer than the grace.
	snd := f.client(t, "snd")
	_, second, _ := takeoverPair(t, f, "a", grace)
	if second.graceUntil.IsZero() {
		t.Fatal("no grace after a takeover from a live holder")
	}
	// The grace runs from after the takeover's lease write, so it ends at least grace after the server stored that. (A
	// time taken before the second Open is too loose a bound: Open can take longer than what a short grace is missing.)
	taken, err := second.leaseKV.Get(context.Background(), second.key)
	if err != nil {
		t.Fatal(err)
	}
	if taken.Revision() != second.leaseRev.Load() {
		t.Fatalf("lease revision %d, the takeover's is %d", taken.Revision(), second.leaseRev.Load())
	}
	if d := second.graceUntil.Sub(taken.Created()); d < grace {
		t.Fatalf("the grace ends %v after the takeover's lease write, want at least %v", d, grace)
	}
	// A prompt sent later than this is not held to the grace: the publish follows the clock read, so leave it room.
	graceUntil := second.graceUntil
	inside := graceUntil.Add(-100 * time.Millisecond)
	got := make(chan PromptEvent, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	var awaited time.Time // when AwaitTakeover returned nil; read after started is closed
	go func() {
		defer close(started)
		if second.AwaitTakeover(ctx) == nil {
			awaited = time.Now()
			_ = second.StartService(ctx, func(p PromptEvent) {
				got <- p
				_ = second.Reply(p.RequestID, "ok", true)
			})
		}
	}()
	var out bytes.Buffer
	short, c2 := context.WithTimeout(ctx, 2*time.Second)
	defer c2()
	sent := time.Now()
	err = Prompt(short, snd.Conn(), snd.Identity(), tkey("snd"), mustSubj(taddr("a")).Prompt, "early", &out)
	switch {
	case !sent.Before(inside):
		t.Logf("the early prompt was sent too late (%v before the grace's end): the grace was not tested", second.graceUntil.Sub(sent))
		if err == nil {
			<-got // rightly delivered; take it so the late prompt is the next one
		}
	case !errors.Is(err, nats.ErrNoResponders):
		t.Fatalf("a prompt inside the grace: error %v, want %v", err, nats.ErrNoResponders)
	default:
		select {
		case p := <-got:
			t.Fatalf("delivered inside the grace: %+v", p)
		default:
		}
	}
	<-started
	if !awaited.IsZero() && awaited.Before(graceUntil) {
		t.Fatalf("AwaitTakeover returned %v before the grace's end", graceUntil.Sub(awaited))
	}
	tested = sent.Before(inside)
	out.Reset()
	if err := Prompt(ctx, snd.Conn(), snd.Identity(), tkey("snd"), mustSubj(taddr("a")).Prompt, "late", &out); err != nil {
		t.Fatal(err)
	}
	if p := <-got; p.Text != "late" {
		t.Fatalf("got %+v", p)
	}
	return tested
}

// The takeover line names the address in its dotted form, this session's earlier serve as the subject, and whole seconds.
// The countdown is checked as a range, not an exact value, so scheduling delay cannot flake it.
func TestGraceWaitLineWording(t *testing.T) {
	var buf bytes.Buffer
	e := &Endpoint{ident: sap.Address{Owner: "acme", Group: "dev", Instance: "alice"}, log: log.New(&buf, "", 0)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.graceUntil = time.Now().Add(6191 * time.Millisecond)
	e.graceWait(ctx)
	m := regexp.MustCompile(`^lease: took acme\.dev\.alice from this session's earlier serve; reading mail in ([0-9]+) s, once that serve has stopped\n$`).FindStringSubmatch(buf.String())
	if m == nil {
		t.Fatalf("line %q does not match the takeover wording", buf.String())
	}
	if n, _ := strconv.Atoi(m[1]); n < 6 || n > 7 {
		t.Fatalf("countdown %d s, want 6 or 7", n)
	}
}
