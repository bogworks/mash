package endpoint

import (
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
