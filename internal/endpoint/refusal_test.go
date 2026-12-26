package endpoint

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/admin"
)

const refusedText = "refused by policy: you may not mail "

// refusedSuffix is the advice sentence of every refusal: stale or narrowed permissions.
const refusedSuffix = "." +
	" If the recipient is an endpoint of this owner, your credentials may be older than the permissions mash issues now, or your permissions were narrowed:" +
	" ask the admin to check them."

// retrySuffix is the last sentence of a refusal that carries the send's key.
func retrySuffix(key string) string {
	return " If you retry, use --id " + key + " (the send tool's id): it sends at most once within " + DuplicateWindowText() + "."
}

// restrictedSender provisions sender "s" whose permissions are admin.Permissions with the owner-wide mail line
// replaced by the mail subjects of the allowed recipients only, and returns its client. (admin.PermissionsTo will do
// this once it lands.)
func (f *fixture) restrictedSender(t *testing.T, allowed ...string) *Endpoint {
	t.Helper()
	p := admin.Permissions(taddr("s"))
	wide := "agents.mail." + f.e.Owner + ".*.*"
	var pub []string
	for _, s := range p.Pub.Allow {
		if s == wide {
			for _, n := range allowed {
				pub = append(pub, taddr(n).MailSubject())
			}
			continue
		}
		pub = append(pub, s)
	}
	if len(pub) != len(p.Pub.Allow)-1+len(allowed) {
		t.Fatalf("permissions template has no %q line: %v", wide, p.Pub.Allow)
	}
	p.Pub.Allow = pub
	c, u := f.e.MintRaw(t, "s", *p)
	if _, err := f.adm.Provision(context.Background(), taddr("s"), u, f.e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	f.creds["s"], f.users["s"] = c, u
	return f.client(t, "s")
}

func wantRefused(t *testing.T, err error, to string, took time.Duration) {
	t.Helper()
	var re *RefusedError
	if !errors.As(err, &re) {
		t.Fatalf("send to %s: %v (after %v), want *RefusedError", to, err, took)
	}
	if re.To != tkey(to) || re.Key == "" || err.Error() != refusedText+tdot(to)+refusedSuffix+retrySuffix(re.Key) {
		t.Fatalf("refusal %+v text %q", re, err.Error())
	}
	if !errors.Is(err, &RefusedError{}) || !errors.Is(err, &RefusedError{To: tkey(to)}) || errors.Is(err, &RefusedError{To: "zz"}) {
		t.Fatalf("errors.Is on %v", err)
	}
	var te *SendTimeoutError
	if errors.As(err, &te) {
		t.Fatalf("a refusal is not a timeout")
	}
	if took > 500*time.Millisecond {
		t.Fatalf("refusal took %v, want well under the 5 s timeout", took)
	}
}

func timedSend(ep *Endpoint, to string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := ep.Send(ctx, tdot(to), "hello "+to, 0)
	return time.Since(start), err
}

func TestSendToADeniedRecipientFailsFast(t *testing.T) {
	f := newFixture(t, "ok", "ok2", "denied", "denied2")
	s := f.restrictedSender(t, "ok", "ok2")

	if _, err := timedSend(s, "ok"); err != nil {
		t.Fatalf("allowed send before: %v", err)
	}
	took, err := timedSend(s, "denied")
	wantRefused(t, err, "denied", took)
	var re *RefusedError
	errors.As(err, &re)
	if re.Subject != taddr("denied").MailSubject() {
		t.Fatalf("subject %q", re.Subject)
	}
	if _, err := timedSend(s, "ok"); err != nil {
		t.Fatalf("allowed send after: %v", err)
	}
	if n := inboxMsgs(t, f, "denied"); n != 0 {
		t.Fatalf("denied inbox holds %d messages", n)
	}
	if n := inboxMsgs(t, f, "ok"); n != 2 {
		t.Fatalf("allowed inbox holds %d messages, want 2", n)
	}
	if n := s.refusals.pending(); n != 0 {
		t.Fatalf("%d waiters left registered", n)
	}
}

func violation(subject string) error {
	return fmt.Errorf("%w: Permissions Violation for Publish to %q", nats.ErrPermissionViolation, subject)
}

func signalled(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// One waiter and a violation is a definite refusal, with the new text.
func TestSoleWaiterViolationRefuses(t *testing.T) {
	r := newRefusals()
	ch, release := r.register("a.b", false)
	defer release(true)
	r.note(violation("a.b"))
	if !signalled(ch) {
		t.Fatal("sole waiter not signalled")
	}
	err := error(&RefusedError{To: "x", Subject: "a.b"})
	if err.Error() != refusedText+"x"+refusedSuffix {
		t.Fatalf("text %q", err.Error())
	}
}

// Changed from "concurrent sends are both signalled and fail fast": a violation cannot be attributed to one of
// several sends, so none is signalled and each stays pending until it is acked, times out or is released.
func TestSeveralWaitersViolationSignalsNone(t *testing.T) {
	r := newRefusals()
	c1, rel1 := r.register("a.b", false)
	c2, rel2 := r.register("a.b", false)
	r.note(violation("a.b"))
	if signalled(c1) || signalled(c2) {
		t.Fatal("an unattributable violation signalled a waiter")
	}
	if n := r.pending(); n != 2 {
		t.Fatalf("pending %d, want 2", n)
	}
	if !r.sawAmbiguous("a.b") {
		t.Fatal("ambiguity not recorded")
	}
	rel1(true)
	if !r.sawAmbiguous("a.b") || r.pending() != 1 {
		t.Fatal("flag must survive until the set empties")
	}
	rel2(true)
	if r.pending() != 0 || r.sawAmbiguous("a.b") {
		t.Fatal("flag leaked past the empty set")
	}
}

// A send after an overlap is a definite refusal again: the flag does not leak across sends.
func TestAmbiguityDoesNotLeakToALaterSend(t *testing.T) {
	r := newRefusals()
	_, rel1 := r.register("a.b", false)
	_, rel2 := r.register("a.b", false)
	r.note(violation("a.b"))
	rel1(true)
	rel2(true)
	ch, rel := r.register("a.b", false)
	defer rel(true)
	if r.sawAmbiguous("a.b") {
		t.Fatal("flag leaked")
	}
	r.note(violation("a.b"))
	if !signalled(ch) {
		t.Fatal("later sole send not refused")
	}
}

// A flagged send that times out says the violation could not be attributed; an unflagged one does not.
func TestAmbiguousTimeoutCarriesClause(t *testing.T) {
	const clause = "; a permission violation on this subject was seen while several sends were in flight, so it could not be attributed (mashctl endpoint permissions ADDRESS shows what an endpoint may publish)"
	f := newFixture(t, "ok")
	s := f.restrictedSender(t, "ok")
	subj := taddr("ok").MailSubject()
	expired := func() error {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // the send ends at its deadline, whatever the server would have said
		_, err := s.Send(ctx, tdot("ok"), "x", 0)
		return err
	}
	var te *SendTimeoutError
	if err := expired(); !errors.As(err, &te) || te.Ambiguous || strings.Contains(err.Error(), clause) {
		t.Fatalf("unflagged send: %v", err)
	}
	// Two other sends are in flight on the subject when a violation arrives.
	_, rel1 := s.refusals.register(subj, false)
	defer rel1(true)
	_, rel2 := s.refusals.register(subj, false)
	defer rel2(true)
	s.refusals.note(violation(subj))
	err := expired()
	if !errors.As(err, &te) || !te.Ambiguous || !strings.HasSuffix(err.Error(), clause) || !errors.Is(err, context.Canceled) {
		t.Fatalf("flagged send: %v", err)
	}
}

// An allowed send acked after a stray violation on its subject still succeeds.
func TestAllowedSendAckedAfterStrayViolationSucceeds(t *testing.T) {
	f := newFixture(t, "ok")
	s := f.restrictedSender(t, "ok")
	subj := taddr("ok").MailSubject()
	s.refusals.note(violation(subj)) // no waiter: dropped
	if _, err := timedSend(s, "ok"); err != nil {
		t.Fatalf("allowed send: %v", err)
	}
	if n := s.refusals.pending(); n != 0 {
		t.Fatalf("%d waiters left", n)
	}
}

func TestDeniedAndAllowedConcurrentSendsDoNotInterfere(t *testing.T) {
	f := newFixture(t, "ok", "ok2", "denied", "denied2")
	s := f.restrictedSender(t, "ok", "ok2")
	var wg sync.WaitGroup
	// Denied recipients get one send each: several concurrent sends to one denied subject are not attributable and
	// would time out (see TestSeveralWaitersViolationSignalsNone).
	copies := func(n string) int {
		if n == "denied" || n == "denied2" {
			return 1
		}
		return 3
	}
	type out struct {
		took time.Duration
		err  error
	}
	res := map[string]*out{}
	for _, n := range []string{"ok", "ok2", "denied", "denied2"} {
		for i := 0; i < copies(n); i++ {
			res[fmt.Sprintf("%s/%d", n, i)] = &out{}
		}
	}
	for _, n := range []string{"ok", "ok2", "denied", "denied2"} {
		for i := 0; i < copies(n); i++ {
			key := fmt.Sprintf("%s/%d", n, i)
			o := res[key]
			wg.Add(1)
			go func() { defer wg.Done(); o.took, o.err = timedSend(s, n) }()
		}
	}
	wg.Wait()
	for key, o := range res {
		to := key[:len(key)-2]
		if to == "denied" || to == "denied2" {
			wantRefused(t, o.err, to, o.took)
		} else if o.err != nil {
			t.Fatalf("allowed send %s: %v", key, o.err)
		}
	}
	if inboxMsgs(t, f, "ok") != 3 || inboxMsgs(t, f, "ok2") != 3 || inboxMsgs(t, f, "denied") != 0 {
		t.Fatalf("inbox counts wrong")
	}
	if n := s.refusals.pending(); n != 0 {
		t.Fatalf("%d waiters left registered", n)
	}
}

// A violation nobody waits on is dropped, and leaves no state that changes a later send.
func TestViolationWithNoWaiterIsDropped(t *testing.T) {
	f := newFixture(t, "ok", "denied")
	s := f.restrictedSender(t)
	subj := taddr("denied").MailSubject()
	s.refusals.note(fmt.Errorf("%w: Permissions Violation for Publish to %q", nats.ErrPermissionViolation, subj))
	if n := s.refusals.pending(); n != 0 {
		t.Fatalf("%d waiters", n)
	}
	took, err := timedSend(s, "denied")
	wantRefused(t, err, "denied", took)
	if n := s.refusals.pending(); n != 0 {
		t.Fatalf("%d waiters left registered", n)
	}
}

// A stale violation for a subject, delivered while a send to a different subject waits, does not refuse that send.
func TestViolationForAnotherSubjectDoesNotRefuse(t *testing.T) {
	f := newFixture(t, "ok", "denied")
	s := f.restrictedSender(t, "ok")
	ch, release := s.refusals.register(taddr("ok").MailSubject(), false)
	defer release(true)
	s.refusals.note(fmt.Errorf("%w: Permissions Violation for Publish to %q", nats.ErrPermissionViolation, taddr("other").MailSubject()))
	s.refusals.note(fmt.Errorf("%w: Permissions Violation for Subscription to %q", nats.ErrPermissionViolation, taddr("ok").MailSubject()))
	select {
	case <-ch:
		t.Fatal("waiter signalled by an unrelated violation")
	default:
	}
}

// When the text does not parse, a denied send behaves as it did before: it waits out its deadline and reports a timeout.
func TestUnparseableViolationFallsBackToTimeout(t *testing.T) {
	f := newFixture(t, "ok", "denied")
	s := f.restrictedSender(t, "ok")
	s.refusals.parse = func(error) (string, bool) { return "", false }

	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	_, err := s.Send(ctx, tdot("denied"), "x", 0)
	var te *SendTimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("got %v, want *SendTimeoutError", err)
	}
	var re *RefusedError
	if errors.As(err, &re) {
		t.Fatal("reported a refusal for text that did not parse")
	}

	// The real parser rejects a violation text without the quoted subject.
	for _, bad := range []string{"nats: permissions violation: something new", `Permissions Violation for Publish to ""`, `Publish to "unterminated`} {
		if sub, ok := parseViolation(fmt.Errorf("%w: %s", nats.ErrPermissionViolation, bad)); ok {
			t.Fatalf("%q parsed as %q", bad, sub)
		}
	}
	// A synthetic error that is not a permission violation never signals.
	ch, release := s.refusals.register("x.y", false)
	defer release(true)
	s.refusals.note(errors.New(`Permissions Violation for Publish to "x.y"`))
	select {
	case <-ch:
		t.Fatal("signalled by a non-violation error")
	default:
	}
	if n := s.refusals.pending(); n != 1 {
		t.Fatalf("pending %d", n)
	}
}

// countingFlush replaces the barrier's flush with one that counts calls, runs during (if non-nil) and returns err.
func countingFlush(s *Endpoint, during func(), err error) *int {
	n := new(int)
	s.refusals.flush = func(context.Context) error {
		*n++
		if during != nil {
			during()
		}
		return err
	}
	return n
}

func cancelledSend(s *Endpoint, to string) error {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.Send(ctx, tdot(to), "x", 0)
	return err
}

// A violation delayed from a send that timed out arrives after the next send starts: the barrier delivers it before
// that send registers, so it is dropped and the next send is not refused.
func TestDelayedViolationFromTimedOutSendDoesNotRefuseNext(t *testing.T) {
	f := newFixture(t, "ok")
	s := f.restrictedSender(t, "ok")
	subj := taddr("ok").MailSubject()
	var te *SendTimeoutError
	if err := cancelledSend(s, "ok"); !errors.As(err, &te) {
		t.Fatalf("send 1: %v", err)
	}
	n := countingFlush(s, func() { s.refusals.note(violation(subj)) }, nil)
	if _, err := timedSend(s, "ok"); err != nil {
		t.Fatalf("send 2 was refused or failed: %v", err)
	}
	if *n != 2 { // the barrier's flush, and the one after its sentinel
		t.Fatalf("flush called %d times, want 2", *n)
	}
	if _, err := timedSend(s, "ok"); err != nil || *n != 2 {
		t.Fatalf("send 3: %v, flush calls %d (barrier must run once per dirty mark)", err, *n)
	}
	if s.refusals.pending() != 0 {
		t.Fatal("waiters left")
	}
}

// When the barrier fails, the next send is unattributable: a real violation during it is not a definite refusal.
func TestFailedBarrierNeverReportsDefiniteRefusal(t *testing.T) {
	f := newFixture(t, "ok", "denied")
	s := f.restrictedSender(t, "ok")
	var te *SendTimeoutError
	if err := cancelledSend(s, "denied"); !errors.As(err, &te) {
		t.Fatalf("send 1: %v", err)
	}
	n := countingFlush(s, nil, errors.New("flush failed"))
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	_, err := s.Send(ctx, tdot("denied"), "x", 0)
	var re *RefusedError
	if errors.As(err, &re) || !errors.As(err, &te) || !te.Ambiguous {
		t.Fatalf("got %v, want an ambiguous *SendTimeoutError", err)
	}
	if *n != 1 || s.refusals.pending() != 0 {
		t.Fatalf("flush calls %d, pending %d", *n, s.refusals.pending())
	}
}

// A failed barrier keeps the dirty mark: the next send runs it again, and the violation from before arrives during it.
func TestFailedBarrierKeepsTheMark(t *testing.T) {
	r := newRefusals()
	const subj = "a.b"
	flushes, fail := 0, true
	r.flush = func(context.Context) error {
		flushes++
		if fail {
			return errors.New("flush failed")
		}
		r.note(violation(subj))
		return nil
	}
	r.markDirty(subj)
	begin := func() <-chan struct{} {
		t.Helper()
		ch, rel, err := r.begin(context.Background(), subj)
		if err != nil {
			t.Fatal(err)
		}
		rel(true)
		return ch
	}
	begin()
	if flushes != 1 || r.dirty[subj] != 1 {
		t.Fatalf("after a failed barrier: %d flushes, %d marks, want 1 and 1", flushes, r.dirty[subj])
	}
	fail = false
	if signalled(begin()) {
		t.Fatal("a violation from before the barrier refused the next send")
	}
	if flushes != 2 || r.dirty[subj] != 0 {
		t.Fatalf("after a barrier that succeeds: %d flushes, %d marks, want 2 and 0", flushes, r.dirty[subj])
	}
	begin()
	if flushes != 2 {
		t.Fatalf("%d flushes with no mark, want 2", flushes)
	}
}

// A send that ended by ack, or by a definite refusal, leaves nothing in flight: no barrier follows.
func TestSettledSendsDoNotMarkDirty(t *testing.T) {
	f := newFixture(t, "ok", "denied")
	s := f.restrictedSender(t, "ok")
	n := countingFlush(s, nil, nil)
	if _, err := timedSend(s, "ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := timedSend(s, "ok"); err != nil || *n != 0 {
		t.Fatalf("after an ack: %v, flush calls %d", err, *n)
	}
	took, err := timedSend(s, "denied")
	wantRefused(t, err, "denied", took)
	took, err = timedSend(s, "denied")
	wantRefused(t, err, "denied", took)
	if *n != 0 {
		t.Fatalf("flush called %d times after settled sends", *n)
	}
}

// A barrier running on a subject holds the next send back until the flush returns, and the dirty mark stays set for
// the whole flush, so a third send waits too instead of skipping the barrier.
func TestBarrierSerialisesSendsOnTheSubject(t *testing.T) {
	r := newRefusals()
	const subj = "a.b"
	started, release := make(chan struct{}), make(chan struct{})
	r.flush = func(context.Context) error { close(started); <-release; return nil }
	r.markDirty(subj)
	type reg struct {
		ch  <-chan struct{}
		rel func(bool)
		err error
	}
	begin := func() chan reg {
		c := make(chan reg, 1)
		go func() {
			ch, rel, err := r.begin(context.Background(), subj)
			c <- reg{ch, rel, err}
		}()
		return c
	}
	first := begin()
	<-started
	second, third := begin(), begin()
	time.Sleep(30 * time.Millisecond)
	r.mu.Lock()
	dirty := r.dirty[subj]
	r.mu.Unlock()
	if dirty == 0 {
		t.Fatal("dirty cleared before the flush returned")
	}
	if n := r.pending(); n != 0 {
		t.Fatalf("%d sends registered during the barrier", n)
	}
	close(release)
	for i, c := range []chan reg{first, second, third} {
		select {
		case g := <-c:
			if g.err != nil {
				t.Fatalf("send %d: %v", i, g.err)
			}
			defer g.rel(true)
		case <-time.After(30 * time.Second):
			t.Fatalf("send %d never registered", i)
		}
	}
	if n := r.pending(); n != 3 {
		t.Fatalf("pending %d, want 3", n)
	}
}

// A send waiting for a barrier gives up with its context and registers nothing.
func TestBarrierWaitIsBoundedByContext(t *testing.T) {
	r := newRefusals()
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	r.flush = func(context.Context) error { close(started); <-release; return nil }
	r.markDirty("a.b")
	go r.begin(context.Background(), "a.b")
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := r.begin(ctx, "a.b"); err == nil {
		t.Fatal("begin did not fail with its context")
	}
}

// fifoHandler models nats.go's error handler goroutine: errors are delivered to note one at a time, in order, each
// after a delay, the way a slow handler would.
type fifoHandler struct {
	q    chan error
	done chan struct{}
}

func newFifoHandler(r *refusals, delay time.Duration) *fifoHandler {
	h := &fifoHandler{q: make(chan error, 16), done: make(chan struct{})}
	go func() {
		defer close(h.done)
		for err := range h.q {
			time.Sleep(delay)
			r.note(err)
		}
	}()
	return h
}

func (h *fifoHandler) stop() { close(h.q); <-h.done }

// sentinelFake wires r like the real client against a server that denies the sentinel: the violation of a send from
// before the barrier is delivered late (longer than the old timer), and the sentinel's violation follows it through
// the same ordered handler.
func sentinelFake(r *refusals, h *fifoHandler, subj string) {
	var flushes atomic.Int32
	r.flush = func(context.Context) error {
		if flushes.Add(1) == 1 {
			h.q <- violation(subj)
		}
		return nil
	}
	r.publish = func(_ context.Context, s string) error {
		h.q <- violation(s)
		return nil
	}
}

// nats.go runs the error handler on its own goroutine: a violation can reach note well after the flush returned. The
// sentinel travels the same ordered path, so settle returns only after it, and the earlier violation is dropped
// before the next send registers. A timer could not wait that long (200 ms, against a 25 ms cap).
func TestSettleCatchesAViolationDeliveredAfterTheFlush(t *testing.T) {
	r := newRefusals()
	const subj = "a.b"
	h := newFifoHandler(r, 100*time.Millisecond) // two deliveries: the old violation at 100 ms, the sentinel at 200 ms
	sentinelFake(r, h, subj)
	r.markDirty(subj)
	ch, rel, err := r.begin(context.Background(), subj)
	if err != nil {
		t.Fatal(err)
	}
	defer rel(true)
	h.stop()
	if signalled(ch) {
		t.Fatal("a violation from before the barrier refused the next send")
	}
	if r.sawAmbiguous(subj) {
		t.Fatal("the barrier left the subject ambiguous")
	}
	r.note(violation(subj))
	if !signalled(ch) {
		t.Fatal("a later violation no longer refuses the sole send")
	}
}

// With a publish that succeeds and no violation coming back (an account that does not deny the sentinel), settle
// still returns: at the sentinel cap, then the quiet check. It must not hang.
func TestSettleWithoutASentinelViolationReturns(t *testing.T) {
	r := newRefusals()
	r.flush = func(context.Context) error { return nil }
	r.publish = func(context.Context, string) error { return nil }
	r.sentinelWait = 50 * time.Millisecond
	r.markDirty("a.b")
	start := time.Now()
	ch, rel, err := r.begin(context.Background(), "a.b")
	if err != nil {
		t.Fatal(err)
	}
	defer rel(true)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("settle took %v", d)
	}
	if signalled(ch) {
		t.Fatal("signalled")
	}
	r.mu.Lock()
	n := len(r.sentinels)
	r.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d sentinels left registered", n)
	}
}

// Where the sentinel is not denied, no violation comes back. The barrier succeeds all the same, as the wait for it ends
// before the barrier's own limit: the mark is cleared, and neither this send nor a later one is blind or waits again.
// sentinelWait is left unset on purpose.
func TestBarrierSucceedsWithoutASentinelViolation(t *testing.T) {
	r := newRefusals()
	const subj = "a.b"
	flushes := 0
	r.flush = func(context.Context) error { flushes++; return nil }
	r.publish = func(context.Context, string) error { return nil }
	r.markDirty(subj) // what a send that timed out leaves
	ch, rel, err := r.begin(context.Background(), subj)
	if err != nil {
		t.Fatal(err)
	}
	if n := r.dirty[subj]; n != 0 {
		t.Fatalf("%d marks left after the barrier", n)
	}
	r.note(violation(subj))
	if !signalled(ch) {
		t.Fatal("the send after the barrier is blind: a violation did not refuse it")
	}
	rel(true)
	before, start := flushes, time.Now()
	_, rel2, err := r.begin(context.Background(), subj)
	if err != nil {
		t.Fatal(err)
	}
	defer rel2(true)
	if d := time.Since(start); flushes != before || d > 500*time.Millisecond {
		t.Fatalf("the next send ran %d more flushes and took %v", flushes-before, d)
	}
}

// The same against a server, with a user that may publish everything.
func TestBarrierClearsTheMarkForAUserThatMayPublishEverything(t *testing.T) {
	f := newFixture(t, "ok")
	p := admin.Permissions(taddr("s"))
	p.Pub.Allow = []string{">"}
	c, u := f.e.MintRaw(t, "s", *p)
	if _, err := f.adm.Provision(context.Background(), taddr("s"), u, f.e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	f.creds["s"], f.users["s"] = c, u
	s := f.client(t, "s")
	subj := taddr("ok").MailSubject()
	var te *SendTimeoutError
	if err := cancelledSend(s, "ok"); !errors.As(err, &te) {
		t.Fatalf("send 1: %v", err)
	}
	if _, err := timedSend(s, "ok"); err != nil {
		t.Fatalf("send 2: %v", err)
	}
	s.refusals.mu.Lock()
	n := s.refusals.dirty[subj]
	s.refusals.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d marks left after the barrier", n)
	}
	if took, err := timedSend(s, "ok"); err != nil || took > 500*time.Millisecond {
		t.Fatalf("send 3: %v after %v", err, took)
	}
}

// A settle that ends with its context still stops promptly.
func TestSettleSentinelWaitIsBoundedByContext(t *testing.T) {
	r := newRefusals()
	r.flush = func(context.Context) error { return nil }
	r.publish = func(context.Context, string) error { return nil }
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if r.settle(ctx) {
		t.Fatal("settle reported success after its context ended")
	}
}

// The sentinel's violation is never a refusal and never taints a waiter, whether or not a barrier is waiting for it.
func TestSentinelViolationNeverRefusesAWaiter(t *testing.T) {
	r := newRefusals()
	c1, rel1 := r.register("a.b", false)
	defer rel1(true)
	r.note(violation(sentinelPrefix + "deadbeef")) // unknown sentinel too
	if signalled(c1) || r.sawAmbiguous("a.b") {
		t.Fatal("sentinel violation affected a waiter")
	}
	c2, rel2 := r.register(sentinelPrefix+"cafe", false) // even a waiter on the sentinel subject
	defer rel2(true)
	r.note(violation(sentinelPrefix + "cafe"))
	if signalled(c2) {
		t.Fatal("sentinel violation signalled a waiter")
	}
}

// When one of two waiters ends unsettled, a violation hitting the remaining one is not a definite refusal; it ends as
// an ambiguous timeout. The flag clears when the set empties.
func TestUnsettledEndTaintsTheRemainingWaiter(t *testing.T) {
	r := newRefusals()
	c1, rel1 := r.register("a.b", false)
	c2, rel2 := r.register("a.b", false)
	rel1(false)
	_ = c1
	if !r.sawAmbiguous("a.b") {
		t.Fatal("set not tainted")
	}
	r.note(violation("a.b"))
	if signalled(c2) {
		t.Fatal("tainted sole waiter was signalled")
	}
	rel2(true)
	if r.sawAmbiguous("a.b") {
		t.Fatal("taint leaked past the empty set")
	}
	c3, rel3 := r.register("a.b", false)
	defer rel3(true)
	r.note(violation("a.b"))
	if !signalled(c3) {
		t.Fatal("later sole send not a definite refusal")
	}
}

// End to end: the remaining send times out carrying the ambiguity clause.
func TestTaintedSoleSendEndsAsAmbiguousTimeout(t *testing.T) {
	f := newFixture(t, "ok", "denied")
	s := f.restrictedSender(t, "ok")
	subj := taddr("denied").MailSubject()
	_, rel1 := s.refusals.register(subj, false) // another send on the subject, still in flight
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	go func() {
		// Release the other send only once ours has registered: on a slow runner an earlier release leaves ours the sole
		// waiter from the start, and the real server violation for the denied subject is then a definite refusal.
		deadline := time.Now().Add(500 * time.Millisecond)
		for s.refusals.pending() < 2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		rel1(false) // it times out; our send is the sole remaining waiter
		time.Sleep(50 * time.Millisecond)
		s.refusals.note(violation(subj))
	}()
	_, err := s.Send(ctx, tdot("denied"), "x", 0)
	var te *SendTimeoutError
	var re *RefusedError
	if errors.As(err, &re) || !errors.As(err, &te) || !te.Ambiguous {
		t.Fatalf("got %v, want an ambiguous *SendTimeoutError", err)
	}
	if n := s.refusals.pending(); n != 0 {
		t.Fatalf("pending %d", n)
	}
}

func TestRefusedErrorCarriesKeyAndRetryText(t *testing.T) {
	err := error(&RefusedError{To: "x", Subject: "a.b", Key: "k9"})
	want := refusedText + "x" + refusedSuffix + " If you retry, use --id k9 (the send tool's id): it sends at most once within " +
		DuplicateWindowText() + "."
	if err.Error() != want {
		t.Fatalf("text %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, &RefusedError{To: "x"}) {
		t.Fatal("errors.Is")
	}
}
