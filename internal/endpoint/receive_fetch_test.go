package endpoint

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
)

// A batch partly taken when the receiver ends is with the server again: Fetch returns the error and no mail.
func TestReceiveFetchPartialThenEnded(t *testing.T) {
	setVar(t, &LeaseWatchEvery, 200*time.Millisecond)
	for _, how := range []string{"name lost", "Stop"} {
		t.Run(how, func(t *testing.T) {
			g := newRig(t, 0)
			g.send("late")
			g.delayed(time.Minute) // the server counts it and does not send it: Fetch waits
			n := pullMessages / 2
			for range n {
				g.send("mail")
			}
			p := g.hold()
			var got []*Received
			var err error
			done := make(chan struct{})
			ctx := ctxFor(t, 30*time.Second)
			go func() {
				defer close(done)
				got, err = p.r.Fetch(ctx, 4*n)
			}()
			untilWithin(t, 15*time.Second, "a batch partly taken", func() bool {
				p.r.mu.Lock()
				defer p.r.mu.Unlock()
				return len(p.r.list) == n && len(p.r.waiting) == 0
			}, nil)
			var next program
			if how == "Stop" {
				p.r.Stop()
			} else {
				g.freeName()
				next = g.open(g.line.url())
				if err := next.ep.TakeName(ctxFor(t, 10*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			<-done
			if len(got) != 0 || err == nil {
				t.Fatalf("Fetch: %d mails, %v", len(got), err)
			}
			if how == "name lost" {
				wantLost(t, "Fetch", err)
				r, err := next.ep.StartReceiving(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(r.Stop)
				next.r = r
			} else {
				p.ep.Close()
				next = g.hold()
			}
			// Handed back, so here long before the server's 30 s are over.
			again, back := ctxFor(t, 10*time.Second), 0
			for back < n {
				got, err := next.r.Fetch(again, n)
				if err != nil {
					t.Fatalf("the next holder got %d of %d: %v", back, n, err)
				}
				back += len(got)
			}
		})
	}
}

// A mail confirmed between what Fetch counts and the server's answer does not stand for the one still on its way.
func TestReceiveFetchConfirmWhileCounting(t *testing.T) {
	g := newRig(t, 0)
	g.send("late")
	g.delayed(2 * time.Second) // on its way
	seq := g.send("now")
	p := g.hold()
	m := g.next(p, seq)
	var once sync.Once
	fetchCounted = func() { once.Do(func() { g.confirm(p, m) }) }
	t.Cleanup(func() { fetchCounted = nil })
	got, err := p.r.Fetch(ctxFor(t, 15*time.Second), 10)
	if err != nil || len(got) != 1 || string(got[0].Mail.Body) != "late" {
		t.Fatalf("Fetch: %d mails, %v; want the one on its way", len(got), err)
	}
}

// The ack of a dropped copy is still on its way when the server answers: Fetch asks again.
func TestReceiveFetchLateAckOfACopy(t *testing.T) {
	g := newRig(t, 0)
	p := g.open(g.line.url())
	l := &stuckLog{free: make(chan struct{})}
	p.ep.log.SetOutput(l)
	p = g.take(p)
	release := sync.OnceFunc(func() { close(l.free) })
	t.Cleanup(release) // first of the cleanups
	subj := taddr("a").MailSubject()
	h, err := identity(t, g.f.creds["b"]).Sign(subj, []byte("twice"), tkey("b"), time.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	nc := g.f.e.ConnAs(t, g.f.creds["b"], tkey("b"))
	publishRaw(t, nc, subj, h.Encode(), "twice")
	publishRaw(t, nc, subj, h.Encode(), "twice")
	m := g.next(p, 1)
	g.confirm(p, m)
	untilWithin(t, 10*time.Second, "the copy", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return len(p.r.waiting) == 1
	}, nil)
	l.blocked.Store(true) // the line about the copy blocks, and its ack comes after it
	if got, err := p.r.Fetch(ctxFor(t, 10*time.Second), 10); err != nil || len(got) != 0 {
		t.Fatalf("Fetch: %d mails, %v", len(got), err)
	}
	if n := g.unconfirmed(); n != 1 {
		t.Fatalf("test setup: the server counts %d, want the copy", n)
	}
	time.AfterFunc(500*time.Millisecond, release)
	start := time.Now()
	got, err := p.r.Fetch(ctxFor(t, 10*time.Second), 10)
	if err != nil || len(got) != 0 || time.Since(start) > 5*time.Second {
		t.Fatalf("Fetch: %d mails, %v after %s", len(got), err, time.Since(start))
	}
}

// slowRefusal is a delivery whose ack is held after the server has it.
type slowRefusal struct {
	jetstream.Msg
	h *heldAt
}

func (m slowRefusal) Ack() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := m.DoubleAck(ctx)
	m.h.pass()
	return err
}

// lateNak is a delivery that the server sends again only after a while, when it is handed back.
type lateNak struct{ jetstream.Msg }

func (m lateNak) Nak() error { return m.NakWithDelay(3 * time.Second) }

// countedNak counts how often it is handed back.
type countedNak struct {
	lateNak
	n *atomic.Int32
}

func (m countedNak) Nak() error { m.n.Add(1); return m.lateNak.Nak() }

// refusedAndLate leaves two mails with the server: one that is refused, delivered to the test, and one on its way.
func (g *rig) refusedAndLate() (refused jetstream.Msg) {
	g.t.Helper()
	publishRaw(g.t, g.f.e.ConnAs(g.t, g.f.creds["b"], tkey("b")), taddr("a").MailSubject(), "", "unsigned")
	c, err := g.js.Consumer(context.Background(), taddr("a").InboxStream(), store.Consumer)
	if err != nil {
		g.t.Fatal(err)
	}
	if refused, err = c.Next(); err != nil {
		g.t.Fatal(err)
	}
	g.send("late")
	g.delayed(2 * time.Second)
	return refused
}

// wantLate fetches, with at run between what each question counts and the server's answer (n counts the questions).
func (g *rig) wantLate(p program, at func(n int)) {
	g.t.Helper()
	n := 0
	fetchCounted = func() { n++; at(n) }
	g.t.Cleanup(func() { fetchCounted = nil })
	got, err := p.r.Fetch(ctxFor(g.t, 15*time.Second), 10)
	if err != nil || len(got) != 1 || string(got[0].Mail.Body) != "late" {
		g.t.Fatalf("Fetch: %d mails, %v; want the one on its way\nlog:\n%s", len(got), err, p.log)
	}
}

// A refused mail that the server no longer counts when it answers does not stand for the one still on its way.
func TestReceiveFetchRefusedWhileCounting(t *testing.T) {
	g := newRig(t, 0)
	m := g.refusedAndLate()
	p := g.hold()
	held := newHeldAt(t)
	done := make(chan struct{})
	g.wantLate(p, func(n int) {
		switch n {
		case 1: // acknowledged, and not yet counted here
			go func() {
				defer close(done)
				p.r.arrive(slowRefusal{Msg: m, h: held})
			}()
			select {
			case <-held.hit:
			case <-time.After(10 * time.Second):
				t.Error("the refusal was not acknowledged")
			}
		case 2: // the first answer is in: the refusal is finished
			held.release()
			<-done
		}
	})
}

// A refused mail that is handed back is still the server's: however often it comes, it stands for no other mail.
func TestReceiveFetchRefusedHandedBack(t *testing.T) {
	setVar(t, &leaseConfirmFor, time.Hour) // a forced verdict holds as long as the test needs it
	g := newRig(t, 0)
	m := g.refusedAndLate()
	p := g.hold()
	confirmed := func(v leaseVerdict) {
		p.ep.live.mu.Lock()
		defer p.ep.live.mu.Unlock()
		p.ep.live.res, p.ep.live.at = v, time.Now()
	}
	var naks atomic.Int32
	g.wantLate(p, func(n int) {
		if n != 2 {
			return
		}
		confirmed(verdictUnknown) // the name cannot be confirmed: the refusal hands the mail back
		defer confirmed(0)
		p.r.arrive(countedNak{lateNak{m}, &naks})
		p.r.arrive(countedNak{lateNak{m}, &naks}) // sent again
	})
	if n := naks.Load(); n != 2 {
		t.Fatalf("handed back %d times, want 2", n)
	}
}

// counted waits until the server has sent seq or counts it and all before it as still to be sent, which can be after the
// publish was acknowledged. None of those may have been dropped unsent.
func (g *rig) counted(seq uint64) {
	g.t.Helper()
	untilWithin(g.t, 10*time.Second, "the mail counted", func() bool {
		ci := g.info()
		return ci.Delivered.Stream+ci.NumPending >= seq
	}, nil)
}

// A credential delivery that cannot be taken is handed back for ever: Fetch does not wait for it.
func TestReceiveFetchCredentialHandedBack(t *testing.T) {
	setVar(t, &credentialRetryDelay, 200*time.Millisecond)
	g := newRig(t, 0)
	tok := g.f.e.Reissue(t, g.f.creds["a"], tdot("a"), credIat(t, g.f.creds["a"])+5)
	p := g.open(g.line.url())
	p.ep.cfg.Creds = filepath.Join(t.TempDir(), "gone.creds") // the delivery cannot be swapped in
	p = g.take(p)
	g.f.mailCredential(t, "a", tok)
	untilWithin(t, 10*time.Second, "the delivery handed back",
		func() bool { return strings.Contains(p.log.String(), "will be retried") }, nil)
	fetch := func(want int) []*Received {
		t.Helper()
		ctx := ctxFor(t, 15*time.Second)
		start := time.Now()
		got, err := p.r.Fetch(ctx, 10)
		if err != nil || len(got) != want || time.Since(start) > 5*time.Second {
			t.Fatalf("Fetch: %d mails, %v after %s; want %d\nlog:\n%s", len(got), err, time.Since(start), want, p.log)
		}
		return got
	}
	fetch(0)
	fetch(0)
	g.counted(g.send("beside"))
	if got := fetch(1); string(got[0].Mail.Body) != "beside" {
		t.Fatalf("Fetch: %q", got[0].Mail.Body)
	}
}

// The receiver ends while Fetch's first question to the server fails: Fetch returns why it ended.
func TestReceiveFetchEndedWhileAsking(t *testing.T) {
	g := newRig(t, 0)
	p := g.hold()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fetchCounted = func() {
		p.r.Stop()
		cancel() // the question fails
	}
	t.Cleanup(func() { fetchCounted = nil })
	if got, err := p.r.Fetch(ctx, 1); len(got) != 0 || !errors.Is(err, errReceiverStopped) {
		t.Fatalf("Fetch: %d mails, %v; want the receiver's own error", len(got), err)
	}
}

// Handed-back mail counts towards the most the server leaves unconfirmed: when it fills that, Fetch returns none.
func TestReceiveFetchHandedBackFills(t *testing.T) {
	g := newRig(t, 0)
	cfg := g.info().Config
	cfg.MaxAckPending = 1
	if _, err := g.js.UpdateConsumer(context.Background(), taddr("a").InboxStream(), cfg); err != nil {
		t.Fatal(err)
	}
	tok := g.f.e.Reissue(t, g.f.creds["a"], tdot("a"), credIat(t, g.f.creds["a"])+5)
	p := g.open(g.line.url())
	p.ep.cfg.Creds = filepath.Join(t.TempDir(), "gone.creds")
	p = g.take(p)
	g.f.mailCredential(t, "a", tok)
	untilWithin(t, 10*time.Second, "the delivery handed back",
		func() bool { return strings.Contains(p.log.String(), "will be retried") }, nil)
	g.send("behind") // not sent while the delivery fills the consumer
	got, err := p.r.Fetch(ctxFor(t, 15*time.Second), 10)
	if err != nil || len(got) != 0 {
		t.Fatalf("Fetch: %d mails, %v\nlog:\n%s", len(got), err, p.log)
	}
}

// stayNak is a delivery whose Nak is not sent: the server keeps it, and it can still be acknowledged.
type stayNak struct{ jetstream.Msg }

func (stayNak) Nak() error { return nil }

// deafAck is a delivery whose ack does not reach the server.
type deafAck struct{ jetstream.Msg }

func (deafAck) Ack() error { return errors.New("not sent") }

// What the Receiver holds as handed back is counted once, and leaves when it passes, is acknowledged or is below the
// floor.
func TestReceiveFetchAside(t *testing.T) {
	setVar(t, &leaseConfirmFor, time.Hour) // a forced verdict holds as long as the test needs it
	for _, then := range []string{"passed", "acknowledged", "ack failed", "below the floor"} {
		t.Run(then, func(t *testing.T) {
			g := newRig(t, 0)
			publishRaw(t, g.f.e.ConnAs(t, g.f.creds["b"], tkey("b")), taddr("a").MailSubject(), "", "unsigned")
			c, err := g.js.Consumer(context.Background(), taddr("a").InboxStream(), store.Consumer)
			if err != nil {
				t.Fatal(err)
			}
			m, err := c.Next()
			if err != nil {
				t.Fatal(err)
			}
			p := g.hold()
			confirmed := func(v leaseVerdict) {
				p.ep.live.mu.Lock()
				defer p.ep.live.mu.Unlock()
				p.ep.live.res, p.ep.live.at = v, time.Now()
			}
			want := func(aside, judged, open int) {
				t.Helper()
				p.r.mu.Lock()
				defer p.r.mu.Unlock()
				if len(p.r.aside) != aside || p.r.judged != judged || p.r.open != open {
					t.Fatalf("aside %d, judged %d, open %d; want %d, %d, %d\nlog:\n%s",
						len(p.r.aside), p.r.judged, p.r.open, aside, judged, open, p.log)
				}
			}
			confirmed(verdictUnknown) // the name cannot be confirmed: the refusal hands the mail back
			p.r.arrive(stayNak{m})
			p.r.arrive(stayNak{m})
			want(1, 1, 0)
			confirmed(0)
			switch then {
			case "passed":
				p.ep.cfg.AcceptUnverified = true
				p.r.arrive(m)
				want(0, 1, 1)
			case "acknowledged":
				p.r.arrive(m)
				want(0, 1, 0)
			case "ack failed":
				p.r.arrive(deafAck{m})
				want(1, 1, 0)
			default:
				p.r.dropDone()
				want(1, 1, 0) // still unacknowledged
				// gone without the Receiver seeing it
				if err := m.DoubleAck(ctxFor(t, 10*time.Second)); err != nil {
					t.Fatal(err)
				}
				p.r.dropDone()
				want(0, 1, 0)
			}
		})
	}
}

// The mailbox is full with copies of a confirmed mail: Fetch drops them, which makes room, and returns what was behind.
func TestReceiveFetchCopiesFillTheLimit(t *testing.T) {
	g := newRig(t, 0)
	g.limit(2)
	subj := taddr("a").MailSubject()
	h, err := identity(t, g.f.creds["b"]).Sign(subj, []byte("thrice"), tkey("b"), time.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	nc := g.f.e.ConnAs(t, g.f.creds["b"], tkey("b"))
	for range 3 {
		publishRaw(t, nc, subj, h.Encode(), "thrice")
	}
	g.send("new")
	p := g.hold()
	g.confirm(p, g.next(p, 1))
	g.waiting(p, 2)
	got, err := p.r.Fetch(ctxFor(t, 15*time.Second), 10)
	if err != nil || len(got) != 1 || got[0].Mail.Seq != 4 {
		t.Fatalf("Fetch: %d mails, %v; want the new one\nlog:\n%s", len(got), err, p.log)
	}
}
