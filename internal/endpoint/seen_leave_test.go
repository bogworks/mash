package endpoint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/msgref"
	"github.com/bogworks/mash/internal/render"
)

// leaveMail is mail of one key: signed as ts, stored d after a fixed time.
func leaveMail(seq uint64, ts string, d time.Duration) delivery.Pending {
	return delivery.Pending{Key: "u\x00n", Ts: ts, Mail: render.Mail{Seq: seq, At: time.Unix(100000, 0).Add(d)}}
}

// takeOne is what dedupe and Receiver.take do with one delivery: true when it is shown.
func (s *seenSet) takeOne(p delivery.Pending) bool {
	if s.dup(p) {
		s.leave(p)
		return false
	}
	s.Mark(p)
	return true
}

func TestSeenCopyOfTheOriginalAfterAResend(t *testing.T) {
	s := newSeenSet(2 * time.Minute)
	if !s.takeOne(leaveMail(1, "a", 0)) || !s.takeOne(leaveMail(3, "b", 10*time.Minute)) {
		t.Fatal("the original or the re-send is not shown")
	}
	if s.takeOne(leaveMail(2, "a", 3*time.Minute)) {
		t.Fatal("a copy of the original is shown")
	}
}

// B is dropped as a repeat of A; a copy of B that comes after C is still a copy.
func TestSeenCopyOfADroppedRepeat(t *testing.T) {
	for _, sameBatch := range []bool{false, true} {
		e, _ := droppedEndpoint(t, &strings.Builder{})
		e.duplicateWindow = 2 * time.Minute
		h := &delivery.Held{Msgs: map[msgref.Ref]delivery.Pending{}}
		seen := newSeenSet(e.dupWindow())
		a, b := leaveMail(1, "a", 0), leaveMail(2, "b", time.Minute)
		b.Msg = &ackCounter{}
		batches := [][]delivery.Pending{{a}, {b}}
		if sameBatch {
			batches = [][]delivery.Pending{{a, b}}
		}
		for _, batch := range batches {
			show := e.dedupe(batch, seen, h)
			if sameBatch {
				for i := range 300 { // the sweep of a large set, before the first is marked
					seen.Mark(delivery.Pending{Key: fmt.Sprint("k", i), Mail: render.Mail{Seq: uint64(100 + i), At: a.Mail.At}})
				}
			}
			for _, p := range show {
				seen.Mark(p)
			}
			for i := range 300 { // gone again: the later re-send is not to sweep this key
				delete(seen.m, fmt.Sprint("k", i))
			}
		}
		if !seen.takeOne(leaveMail(4, "c", 10*time.Minute)) {
			t.Fatal("the later re-send is not shown")
		}
		if seen.takeOne(leaveMail(3, "b", 3*time.Minute)) {
			t.Fatalf("same batch %v: a copy of the dropped repeat is shown", sameBatch)
		}
	}
}

func TestSeenDroppedRepeat(t *testing.T) {
	a, b := leaveMail(1, "a", 0), leaveMail(2, "b", time.Minute)
	s := newSeenSet(2 * time.Minute)
	s.takeOne(a)
	s.takeOne(b)
	if s.dup(leaveMail(3, "c", 150*time.Second)) {
		t.Fatal("the dropped repeat opened a window")
	}
	for _, other := range []bool{false, true} {
		s = newSeenSet(2 * time.Minute)
		s.takeOne(a)
		s.takeOne(b)
		if other {
			s.takeOne(leaveMail(4, "c", 10*time.Minute))
		}
		s.Forget(a)
		if !s.takeOne(a) {
			t.Fatalf("another shown %v: the redelivery of a forgotten mail is dropped", other)
		}
	}
	s = newSeenSet(2 * time.Minute)
	for i := range seenPerKey + 10 {
		s.takeOne(leaveMail(uint64(1+i), fmt.Sprint(i), time.Duration(i)*2*time.Minute))
		s.leave(leaveMail(uint64(5000+i), fmt.Sprint("r", i), time.Duration(i)*2*time.Minute))
	}
	en := s.m["u\x00n"]
	if _, ok := en.tss["9"]; ok || len(en.tss) != seenPerKey || len(en.left) != seenPerKey {
		t.Fatalf("%d shown and %d left are kept, the oldest among them: %v", len(en.tss), len(en.left), ok)
	}
}

// mainSeen is the rule of origin/main (mail.go), without its pruning of the keys and the sequences shown.
type mainSeen struct {
	m    map[string]seenEntry
	seqs map[msgref.Ref]bool
}

func (s *mainSeen) dup(p delivery.Pending, window time.Duration) bool {
	if s.seqs[refOf(p.Mail)] {
		return true
	}
	en, ok := s.m[p.Key]
	if !ok {
		return false
	}
	if en.ref == refOf(p.Mail) || p.Mail.At.Sub(en.at) < window {
		return true
	}
	_, copied := en.tss[p.Ts]
	return p.Ts != "" && copied
}

func (s *mainSeen) mark(p delivery.Pending, retention time.Duration) {
	tss := map[string]time.Time{}
	for ts, at := range s.m[p.Key].tss {
		if p.Mail.At.Sub(at) < retention {
			tss[ts] = at
		}
	}
	tss[p.Ts] = p.Mail.At
	s.m[p.Key] = seenEntry{ref: refOf(p.Mail), at: p.Mail.At, tss: tss}
	s.seqs[refOf(p.Mail)] = true
}

// Every history of 2 to 4 deliveries of one key, in every order. A mail is a copy when its signed timestamp was shown
// before, or was on a dropped mail stored earlier than it. It is genuine when it is no copy and a window or more from
// every delivery shown: we show the genuine ones, and only those.
func TestSeenAgainstTheRuleOfMain(t *testing.T) {
	const w = 2 * time.Minute
	var all []delivery.Pending
	for _, ts := range []string{"a", "b", "c", "d"} {
		for _, m := range []float64{0, 1, 2.5, 3, 5, 10} {
			all = append(all, leaveMail(0, ts, time.Duration(m*float64(time.Minute))))
		}
	}
	classes := map[string]int{}
	var walk func(hist []delivery.Pending)
	walk = func(hist []delivery.Pending) {
		if len(hist) >= 2 {
			ours, old := newSeenSet(w), &mainSeen{m: map[string]seenEntry{}, seqs: map[msgref.Ref]bool{}}
			var shown, dropped []delivery.Pending
			for i, p := range hist {
				p.Mail.Seq = uint64(i + 1)
				wasShown := slices.ContainsFunc(shown, func(q delivery.Pending) bool { return q.Ts == p.Ts })
				after := slices.ContainsFunc(dropped, func(q delivery.Pending) bool { return q.Ts == p.Ts && p.Mail.At.After(q.Mail.At) })
				near := slices.ContainsFunc(shown, func(q delivery.Pending) bool { return p.Mail.At.Sub(q.Mail.At).Abs() < w })
				genuine := !wasShown && !after && !near
				we := ours.takeOne(p)
				was := !old.dup(p, w)
				if was { // main records nothing of what it drops
					old.mark(p, ours.retention())
				}
				if we {
					shown = append(shown, p)
				} else {
					dropped = append(dropped, p)
				}
				if genuine && !we {
					t.Fatalf("a genuine mail is dropped: %s", leaveText(hist[:i+1]))
				}
				if we && !genuine {
					t.Fatalf("a copy is shown, or one near a mail shown: %s", leaveText(hist[:i+1]))
				}
				if was == we || i != len(hist)-1 {
					continue
				}
				class := "main drops, we show: genuine"
				if was {
					class = fmt.Sprintf("main shows, we drop: shown before %v, after a dropped one %v, near one shown %v",
						wasShown, after, near)
				}
				if classes[class] == 0 {
					t.Logf("%s, for one: %s", class, leaveText(hist))
				}
				classes[class]++
			}
		}
		if len(hist) == 4 {
			return
		}
		for _, p := range all {
			walk(append(hist, p))
		}
	}
	walk(make([]delivery.Pending, 0, 4))
	t.Logf("histories by class of difference in the last delivery: %v", classes)
}

func leaveText(hist []delivery.Pending) string {
	var b strings.Builder
	for _, p := range hist {
		fmt.Fprintf(&b, " (%s, %v)", p.Ts, p.Mail.At.Sub(time.Unix(100000, 0)))
	}
	return b.String()
}

// A copy gathered with its original does not stand for it when the delivery of the original fails.
func TestSeenCopyInTheBatchOfAFailedDelivery(t *testing.T) {
	e, _ := droppedEndpoint(t, &strings.Builder{})
	e.duplicateWindow = 2 * time.Minute
	h := &delivery.Held{Msgs: map[msgref.Ref]delivery.Pending{}}
	seen := newSeenSet(e.dupWindow())
	of := func(seq uint64, d time.Duration) delivery.Pending {
		p := leaveMail(seq, "a", d)
		p.Msg = &ackCounter{}
		return p
	}
	var shown int
	fail := true
	deliver := func(string, map[string]string) error {
		if fail {
			fail = false
			return errors.New("not written")
		}
		shown++
		return nil
	}
	for _, batch := range [][]delivery.Pending{{of(1, 0), of(2, 0)}, {of(1, 0)}, {of(3, 3*time.Minute)}} {
		if show := e.dedupe(batch, seen, h); len(show) > 0 {
			e.deliverBatch(deliver, show, seen)
		}
	}
	if shown != 1 {
		t.Fatalf("shown %d times, want once", shown)
	}
}

// keyRig runs batches of one key through dedupe and delivery, and says how many mails of a batch were written.
func keyRig(t *testing.T) (e *Endpoint, run func(fail bool, batch ...delivery.Pending) int) {
	e, _ = droppedEndpoint(t, &strings.Builder{})
	e.duplicateWindow = 2 * time.Minute
	h := &delivery.Held{Msgs: map[msgref.Ref]delivery.Pending{}}
	seen := newSeenSet(e.dupWindow())
	return e, func(fail bool, batch ...delivery.Pending) int {
		var written int
		if show := e.dedupe(batch, seen, h); len(show) > 0 {
			e.deliverBatch(func(string, map[string]string) error {
				if fail {
					return errors.New("not written")
				}
				written = len(show)
				return nil
			}, show, seen)
		}
		return written
	}
}

func keyMail(seq uint64, ts string, d time.Duration) delivery.Pending {
	p := leaveMail(seq, ts, d)
	p.Msg = &ackCounter{}
	return p
}

// A copy stored after the original, dropped near a re-send, does not stand for the original that was never shown.
func TestSeenRedeliveryAfterALaterCopyWasDropped(t *testing.T) {
	_, run := keyRig(t)
	a := keyMail(1, "a", 0)
	run(true, a)
	if run(false, keyMail(2, "b", 10*time.Minute)) != 1 {
		t.Fatal("the re-send is not shown")
	}
	if run(false, keyMail(3, "a", 11*time.Minute)) != 0 {
		t.Fatal("the copy near the re-send is shown")
	}
	if run(false, a) != 1 {
		t.Fatal("the redelivery of the original, never shown, is dropped")
	}
	if run(false, keyMail(4, "a", 20*time.Minute)) != 0 || run(false, keyMail(5, "b", 30*time.Minute)) != 0 {
		t.Fatal("a later copy is shown")
	}
}

// A repeat left unacknowledged comes back before the mail it repeated, whose delivery failed: it is shown.
func TestSeenRedeliveryOfAnUnackedRepeat(t *testing.T) {
	e, run := keyRig(t)
	dir := e.cfg.StateDir
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.cfg.StateDir = filepath.Join(file, "x") // the drop of b cannot be recorded
	a, b := keyMail(1, "a", 0), keyMail(2, "b", time.Minute)
	run(true, a, b)
	e.cfg.StateDir = dir
	if n := b.Msg.(*ackCounter).acks; n != 0 {
		t.Fatalf("the repeat is acknowledged %d times", n)
	}
	if run(false, b) != 1 {
		t.Fatal("the redelivery of the repeat is dropped")
	}
	if run(false, a) != 0 {
		t.Fatal("the first is shown within the window of the repeat")
	}
	if run(false, keyMail(3, "a", 20*time.Minute)) != 0 || run(false, keyMail(4, "b", 30*time.Minute)) != 0 {
		t.Fatal("a later copy is shown")
	}
}

// The sweep of a large set keeps the key of the mail being marked: its earlier timestamps are still needed.
func TestSeenSweepKeepsTheKeyOfTheMail(t *testing.T) {
	s := newSeenSet(2 * time.Minute)
	s.takeOne(leaveMail(1, "a", 0))
	for i := range 300 {
		s.Mark(delivery.Pending{Key: fmt.Sprint("k", i), Mail: render.Mail{Seq: uint64(100 + i), At: leaveMail(0, "", 0).Mail.At}})
	}
	if !s.takeOne(leaveMail(3, "b", 10*time.Minute)) {
		t.Fatal("the re-send is not shown")
	}
	if s.takeOne(leaveMail(2, "a", 3*time.Minute)) {
		t.Fatal("a copy of the original is shown")
	}
}

// A forgotten mail takes only its own timestamp with it: that of a dropped repeat stays.
func TestSeenForgetKeepsTheDroppedRepeat(t *testing.T) {
	s := newSeenSet(2 * time.Minute)
	a := leaveMail(1, "a", 0)
	s.takeOne(a)
	if s.takeOne(leaveMail(2, "b", time.Minute)) {
		t.Fatal("the repeat is shown")
	}
	s.Forget(a)
	if !s.takeOne(a) {
		t.Fatal("the redelivery of the forgotten mail is dropped")
	}
	if s.takeOne(leaveMail(3, "b", 10*time.Minute)) {
		t.Fatal("a copy of the dropped repeat is shown")
	}
}

// The sweep of a large set keeps a key while a dropped repeat of it is recent, and takes it once all of it is old.
func TestSeenSweepKeepsARecentDroppedRepeat(t *testing.T) {
	s := newSeenSet(2 * time.Minute)
	other := func(n int, d time.Duration) {
		at := leaveMail(0, "", d).Mail.At
		s.Mark(delivery.Pending{Key: fmt.Sprint("k", n), Mail: render.Mail{Seq: uint64(100 + n), At: at}})
	}
	for i := range 300 {
		other(i, 0)
	}
	s.takeOne(leaveMail(1, "a", 0))
	if s.takeOne(leaveMail(2, "b", 110*time.Second)) {
		t.Fatal("the repeat is shown")
	}
	only := leaveMail(3, "c", 110*time.Second) // a key that has only left
	only.Key = "u\x00only"
	s.leave(only)
	other(1000, s.retention())
	if _, ok := s.m[only.Key]; !ok {
		t.Fatal("the key with a recent dropped repeat only is gone")
	}
	if s.takeOne(leaveMail(4, "b", 6*time.Minute)) {
		t.Fatal("a copy of the dropped repeat is shown")
	}
	for i := range 300 { // large again
		other(2000+i, s.retention())
	}
	other(1001, 30*time.Minute)
	for _, k := range []string{"u\x00n", only.Key} {
		if en, ok := s.m[k]; ok {
			t.Fatalf("%q is kept with everything old: %+v", k, en)
		}
	}
}

// Receiver.take leaves the timestamp of a repeat it drops.
func TestReceiveLeavesTheTimestampOfADup(t *testing.T) {
	g := newRig(t, 0)
	p := g.hold()
	g.sendSigned("original", "same-id")
	time.Sleep(1200 * time.Millisecond) // signed timestamps are whole seconds: the two must differ
	g.sendSigned("re-send", "same-id")
	m, err := p.r.Next(ctxFor(t, 10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	g.confirm(p, m)
	g.nothing(p, 2*time.Second)
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	if en := p.r.seen.m[m.PublicKey+"\x00"+m.Nonce]; len(en.tss) != 1 || len(en.left) != 1 {
		t.Fatalf("shown %d, left %d, want 1 and 1", len(en.tss), len(en.left))
	}
}

// The name is found free, or lost, while the read that confirms it is under way: the answer is not held.
func TestReceiveVerdictLooksAgainAfterTheRead(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, time.Hour)
	setVar(t, &receiveTidy, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	for _, lost := range []bool{false, true} {
		for _, act := range []string{"next", "confirm"} {
			t.Run(fmt.Sprintf("lost %v, %s", lost, act), func(t *testing.T) {
				g := newRig(t, 0)
				p := g.hold()
				var m *Received
				seq := g.send("one")
				if act == "confirm" {
					m = g.next(p, seq)
				} else {
					untilWithin(t, 5*time.Second, "the mail waiting", func() bool {
						p.r.mu.Lock()
						defer p.r.mu.Unlock()
						return len(p.r.waiting) == 1
					}, nil)
				}
				reached, release := make(chan struct{}), make(chan struct{})
				kv, _, _ := p.ep.heldLease()
				first := true
				p.ep.live.mu.Lock()
				p.ep.live.res = 0
				p.ep.live.get = func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
					if first { // under live.mu
						first = false
						close(reached)
						<-release
						ctx = context.Background()
					}
					return kv.Get(ctx, key)
				}
				p.ep.live.mu.Unlock()
				done := make(chan error, 1)
				go func() {
					if act == "confirm" {
						done <- p.r.Confirm(ctxFor(t, 2*time.Second), m)
						return
					}
					got, _, err := p.r.take(context.Background())
					if got != nil {
						err = errors.New("handed out")
					}
					done <- err
				}()
				<-reached
				if lost {
					p.ep.leaseGone.Store(true)
				} else {
					p.ep.nameFree.Store(true)
				}
				close(release)
				err := <-done
				if act == "next" && err != nil {
					t.Fatal(err)
				}
				if act == "confirm" && err == nil {
					t.Fatal("confirmed")
				}
				if n := g.unconfirmed(); n != 1 {
					t.Fatalf("%d unconfirmed, want 1", n)
				}
			})
		}
	}
}
