package endpoint

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	openHeartbeat = 500 * time.Millisecond
	openExpires   = 4 * openHeartbeat
	// openQuiet is long enough for a request to end and for the silence timer to fire, more than once.
	openQuiet = 6 * openHeartbeat
)

// openWorld is a pullWorld with n stored messages that do not come again while the test runs.
func openWorld(t *testing.T, n int) *pullWorld {
	t.Helper()
	w := newPullWorld(t)
	w.consumer(5 * time.Minute)
	for i := range n {
		w.publish(nil, fmt.Sprint(i))
	}
	return w
}

func (w *pullWorld) pullOpen(handle func(jetstream.Msg) bool) *inboxPull {
	w.t.Helper()
	p, err := pullInboxOpen(w.nc, "S", "c", openExpires, openHeartbeat, handle, w.logf)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(p.Stop)
	return p
}

// Messages kept open count against the loop, across a reconnect too, until Taken.
func TestPullKeepsOpenMessagesCounted(t *testing.T) {
	t.Parallel()
	w := openWorld(t, 250)
	var mu sync.Mutex
	arrived, taken, most := 0, 0, 0
	p := w.pullOpen(func(jetstream.Msg) bool {
		mu.Lock()
		defer mu.Unlock()
		arrived++
		most = max(most, arrived-taken)
		return true
	})
	count := func() int { mu.Lock(); defer mu.Unlock(); return arrived }
	take := func(n int) {
		mu.Lock()
		taken += n
		mu.Unlock()
		p.Taken(n)
	}
	stays := func(when string, mails, asks int) {
		t.Helper()
		time.Sleep(openQuiet)
		if n, a := count(), w.nAsks(); n != mails || a != asks {
			t.Errorf("%s: %d arrived after %d requests, want %d after %d", when, n, a, mails, asks)
		}
	}
	soon(t, "the first messages", func() bool { return count() >= 100 })
	stays("all open", 100, 1)
	w.e.Restart(t)
	soon(t, "the connection", w.nc.IsConnected)
	soon(t, "the stream", func() bool { _, err := w.js.Stream(context.Background(), "S"); return err == nil })
	stays("after a reconnect", 100, 1)
	take(40)
	stays("more than half open", 100, 1)
	take(11)
	soon(t, "more messages", func() bool { return count() >= 151 })
	stays("full again", 151, 2)
	take(100)
	soon(t, "the rest", func() bool { return count() == 250 })
	mu.Lock()
	defer mu.Unlock()
	if most != 100 {
		t.Errorf("%d open at once, want 100", most)
	}
}

// Taken one by one, all that was kept open arrives once and in order.
func TestPullTakenOneByOne(t *testing.T) {
	t.Parallel()
	const mails = 250
	w := openWorld(t, mails)
	list := make(chan jetstream.Msg, 2*mails)
	p := w.pullOpen(func(m jetstream.Msg) bool {
		list <- m
		return true
	})
	for i := range mails {
		select {
		case m := <-list:
			if s := string(m.Data()); s != fmt.Sprint(i) {
				t.Fatalf("message %s in place %d", s, i)
			}
			_ = m.Ack()
			p.Taken(1)
		case <-time.After(30 * time.Second):
			t.Fatalf("no message %d", i)
		}
	}
	soon(t, "all acknowledged", func() bool { u, n := w.unacked(); return u+n == 0 })
	time.Sleep(openQuiet)
	if len(list) != 0 {
		t.Errorf("%d messages came twice", len(list))
	}
}

// Taken may be called from inside the handler, from several goroutines and after the end.
func TestPullTakenFromTheHandlerAndAfterTheEnd(t *testing.T) {
	t.Parallel()
	for _, drain := range []bool{true, false} {
		t.Run(fmt.Sprintf("drain %v", drain), func(t *testing.T) {
			t.Parallel()
			const mails = 150
			w := openWorld(t, mails)
			var p *inboxPull
			ready := make(chan struct{})
			var others sync.WaitGroup
			p = w.pullOpen(func(m jetstream.Msg) bool {
				<-ready
				w.take(m)
				p.Taken(1)
				others.Add(1)
				go func() {
					defer others.Done()
					p.Taken(0)
				}()
				return true
			})
			close(ready)
			soon(t, "all mail", func() bool { return w.nGot() == mails })
			if drain {
				p.Drain()
			} else {
				p.Stop()
			}
			p.Taken(1)
			waitClosed(t, p.Closed())
			p.Taken(1000)
			others.Wait()
		})
	}
}
