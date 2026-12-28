package mash

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/testenv"
)

// holdCallbacks holds up the client's callbacks, which run one at a time, in the report of a refused publish. held is
// the log e was opened with.
func holdCallbacks(t *testing.T, e *Endpoint, held *heldLog) {
	t.Helper()
	t.Cleanup(held.release) // before Close
	if err := e.ep.Conn().Publish("not.allowed", nil); err != nil {
		t.Fatal(err)
	}
	held.wait(t)
}

// The connection is lost and made again while Who or Ask waits, and no callback says so: both ask again all the same.
// With one server the client is not back at once, so both wait for it first.
func TestWhoAndAskAfterAReconnectWithTheCallbacksHeld(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) { _ = ep.Reply(p.RequestID, p.Text, true) })
	once := func(n int32) int {
		if n == 1 {
			return dropConn
		}
		return passOn
	}
	for _, servers := range []int{2, 1} {
		open := func() *Endpoint {
			o, held := a, newHeldLog("nats: ")
			o.Servers, o.Log = flaky(t, d.env.URL, once)[:servers], slog.New(held)
			e := openOK(t, o)
			holdCallbacks(t, e, held)
			return e
		}

		e := open()
		want := []Peer{{Address: alice}, {Address: peer, Online: true}}
		if got, err := e.Who(within(t, 30*time.Second)); err != nil || !slices.Equal(got, want) {
			t.Errorf("%d servers: got %+v, %v", servers, got, err)
		}
		if n := e.ep.Conn().Stats().Reconnects; n != 1 {
			t.Errorf("%d reconnects: nothing was tested", n)
		}

		e = open()
		if got, err := e.Ask(within(t, 30*time.Second), peer, "echo"); err != nil || got != "echo" {
			t.Errorf("%d servers: %q %v", servers, got, err)
		}
		if n := e.ep.Conn().Stats().Reconnects; n != 1 {
			t.Errorf("%d reconnects: nothing was tested", n)
		}
	}
}

// The same between two pieces of an answer: the end comes, a piece is gone, and no callback says so. The client, asked
// afterwards, says so, or does not answer.
func TestAskConnectionLostWithTheCallbacksHeld(t *testing.T) {
	t.Parallel()
	t.Run("the client answers", func(t *testing.T) { lostWithTheCallbacksHeld(t, false) })
	t.Run("the client does not answer", func(t *testing.T) { lostWithTheCallbacksHeld(t, true) })
}

func lostWithTheCallbacksHeld(t *testing.T, silent bool) {
	t.Helper()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	prompted := make(chan func(piece string, last bool), 2)
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) {
		prompted <- func(piece string, last bool) {
			_ = ep.Reply(p.RequestID, piece, last)
			_ = ep.Conn().Flush()
		}
	})
	g := newGate(t, d.env.URL)
	held := newHeldLog("nats: ")
	a.Servers, a.Log = []string{g.url}, slog.New(held)
	e := openOK(t, a)
	holdCallbacks(t, e, held)
	if silent {
		open := make(chan struct{})
		t.Cleanup(func() { close(open) })
		e.beforeAskedAfter = func() { <-open }
	}
	type res struct {
		answer string
		err    error
	}
	out := make(chan res, 1)
	go func() {
		answer, err := e.Ask(within(t, 40*time.Second), peer, "x")
		out <- res{answer, err}
	}()
	var send func(string, bool)
	select {
	case send = <-prompted:
	case r := <-out:
		t.Fatalf("%q %v", r.answer, r.err)
	}
	nc := e.ep.Conn()
	send("a", false)
	time.Sleep(300 * time.Millisecond) // for the piece to arrive
	g.set(gateRefuses)
	eventually(t, "down", func() bool { return nc.Status() != nats.CONNECTED })
	send("b", false)
	g.set(gateOpen)
	eventually(t, "up", func() bool { return nc.Status() == nats.CONNECTED })
	if err := nc.Flush(); err != nil { // the server has the subscription again
		t.Fatal(err)
	}
	send("c", true)
	r := <-out
	wantKind(t, r.err, ErrUnreachable)
	if r.answer != "ac" || !strings.Contains(r.err.Error(), "part of the answer may be missing"+mayHaveIt) {
		t.Errorf("%q %v", r.answer, r.err)
	}
	wantCutText(t, r.err, silent)
	if down, n := e.ep.ConnState(); down || n != 0 {
		t.Errorf("down %v, %d reconnects told: the callbacks were not held", down, n)
	}
}

// wantCutText is that err says what is known of the loss: it may have been, or it was.
func wantCutText(t *testing.T, err error, unsure bool) {
	t.Helper()
	if err == nil {
		return // told of by the caller
	}
	s := err.Error()
	if unsure != strings.Contains(s, "the connection may have been lost while Ask waited") ||
		unsure == strings.Contains(s, "the connection was lost while Ask waited") ||
		unsure == strings.Contains(s, cannotReach) {
		t.Errorf("unsure %t: %q", unsure, s)
	}
	if !errors.Is(err, ErrUnreachable) || !errors.Is(err, nats.ErrDisconnected) {
		t.Errorf("unsure %t: not ErrUnreachable and ErrDisconnected: %q", unsure, s)
	}
}

// A cut answer whose end never comes says that a part may be missing, also when the wait is what ended.
func TestAskConnectionLostAndNoEnd(t *testing.T) {
	t.Parallel()
	var g *gate
	_, e, got := waiting(t, func(d *deployment) string { g = newGate(t, d.env.URL); return g.url })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-got
		time.Sleep(300 * time.Millisecond) // for the piece to arrive
		g.set(gateRefuses)
		for !e.ep.Down() && ctx.Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
		g.set(gateOpen)
		for e.ep.Down() && ctx.Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	answer, err := askFails(t, e, ctx, peer, "x", ErrUnreachable, "part of the answer may be missing"+mayHaveIt)
	if answer != "part" || !errors.Is(err, context.Canceled) {
		t.Errorf("%q %v", answer, err)
	}
}
