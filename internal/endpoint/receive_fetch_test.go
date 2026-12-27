package endpoint

import (
	"sync"
	"testing"
	"time"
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
			if how == "Stop" {
				p.r.Stop()
			} else {
				g.freeName()
				if err := g.open(g.line.url()).ep.TakeName(ctxFor(t, 10*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			<-done
			if len(got) != 0 || err == nil {
				t.Fatalf("Fetch: %d mails, %v", len(got), err)
			}
			if how == "name lost" {
				wantLost(t, "Fetch", err)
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
