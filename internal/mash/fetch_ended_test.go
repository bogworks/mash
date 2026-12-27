package mash

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// A batch partly taken when the name is lost is with the server again: Fetch returns the error and no mail.
func TestFetchPartialThenNameLost(t *testing.T) {
	shortWatch(t)
	d, a, _, other := holdPair(t)
	send := func() {
		t.Helper()
		if _, err := other.Send(context.Background(), alice, "x", SendOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// The first is taken by another puller and sent again late: the server counts it, so Fetch waits.
	send()
	js, ci := d.inbox(t, alice)
	cons, err := js.Consumer(context.Background(), ci.Stream, ci.Name)
	if err != nil {
		t.Fatal(err)
	}
	var m jetstream.Msg
	if m, err = cons.Next(); err != nil {
		t.Fatal(err)
	}
	if err := m.NakWithDelay(time.Minute); err != nil {
		t.Fatal(err)
	}
	const n = 50 // as many as Fetch takes before it has all
	for range n {
		send()
	}
	e := openOK(t, a)
	holdOK(t, e)
	var got []*Mail
	done := make(chan struct{})
	ctx := within(t, 30*time.Second)
	go func() {
		defer close(done)
		got, err = e.Fetch(ctx, 4*n)
	}()
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) { // until all of it was delivered
		_, ci := d.inbox(t, alice)
		if ci.NumAckPending == n+1 {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("delivered and unacknowledged: %d, want %d", ci.NumAckPending, n+1)
		}
	}
	for start := time.Now(); e.rcv.Held() < n; time.Sleep(10 * time.Millisecond) { // until it has taken what is there
		if time.Since(start) > 10*time.Second {
			t.Fatalf("taken: %d, want %d", e.rcv.Held(), n)
		}
	}
	select {
	case <-done:
		t.Fatalf("Fetch did not wait: %d, %v", len(got), err)
	default:
	}
	d.takeOver(t)
	<-done
	if len(got) != 0 {
		t.Fatalf("Fetch gave %d mails with %v", len(got), err)
	}
	wantKind(t, err, ErrNameHeld)
}
