package mash

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/testenv"
)

// cutter is a gate with two addresses that can be cut at a chosen request. Once cut, a client with both is let in at
// the other one at once and hears nothing there, so it holds its lock from then until its connect timeout.
type cutter struct {
	gate
	urls []string
	mark atomic.Pointer[string]
	ends atomic.Pointer[time.Time] // when the time of the call that is cut ends
}

func newCutter(t *testing.T, url string) *cutter {
	t.Helper()
	c := &cutter{}
	serve := func(client net.Conn) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch c.mode {
		case gateRefuses:
			_ = client.Close()
			return
		case gateSilent:
			c.open, c.held = append(c.open, client), c.held+1
			return
		}
		s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
		if err != nil {
			_ = client.Close()
			return
		}
		c.open = append(c.open, client, s)
		var deaf atomic.Bool // nothing from the server reaches the client any more
		go func() {
			buf := make([]byte, 64<<10)
			for {
				n, err := s.Read(buf)
				if err == nil && !deaf.Load() {
					_, err = client.Write(buf[:n])
				}
				if err != nil {
					_ = client.Close()
					return
				}
			}
		}()
		go func() {
			defer s.Close()
			buf := make([]byte, 64<<10)
			var tail []byte
			for {
				n, err := client.Read(buf)
				if err != nil {
					return
				}
				got := append(tail, buf[:n]...)
				mark := c.mark.Load()
				cut := mark != nil && bytes.Contains(got, []byte(*mark)) && c.mark.CompareAndSwap(mark, nil)
				if cut {
					deaf.Store(true)
				}
				tail = append([]byte(nil), got[max(0, len(got)-32):]...)
				if _, err := s.Write(buf[:n]); err != nil {
					return
				}
				if cut {
					time.Sleep(20 * time.Millisecond) // for the server to do what was asked
					c.set(gateSilent)
					return
				}
			}
		}()
	}
	for range 2 {
		c.urls = append(c.urls, "nats://"+listen(t, serve))
	}
	return c
}

// running says whether some goroutine is in the function.
func running(function string) bool {
	buf := make([]byte, 4<<20)
	return bytes.Contains(buf[:runtime.Stack(buf, true)], []byte(function))
}

// abandonedCall is how a stack names a goroutine of beside: by the package's path in the module.
const abandonedCall = "github.com/bogworks/mash.beside["

// noneAbandoned waits until no call that was given up is still running.
func noneAbandoned(t *testing.T) {
	t.Helper()
	eventually(t, "no abandoned call", func() bool { return !running(abandonedCall) })
}

// stillHeld checks that the client is still at its first silent address, in the attempt to connect, where it holds its
// lock: a call that has returned did not wait for it. The call that was given up is still running, which also shows
// that noneAbandoned looks for a name that stacks have. The client leaves a held connection open when it gives up, so
// this looks at the client too. It also checks that the call returned soon after its time had ended.
func stillHeld(t *testing.T, g *cutter) {
	t.Helper()
	returned := time.Now()
	if end := g.ends.Load(); end != nil && returned.Sub(*end) > lateReturn {
		t.Errorf("the call returned %v after its time had ended", returned.Sub(*end))
	}
	if !running(abandonedCall) {
		t.Errorf("no goroutine is in %s while the client is held", abandonedCall)
	}
	connecting := running("(*Conn).createConn(") || running("(*Conn).processConnectInit(")
	if n := g.holds(); n != 1 || !connecting {
		t.Errorf("the call did not return while the client was held: %d held connections, connecting %v", n, connecting)
	}
}

// cutTimeout is the call_timeout of the calls that are cut: time enough to reach the cut.
const cutTimeout = 5 * time.Second

// lateReturn is how long after its time a cut call may return: a crowded machine keeps it, and the default
// call_timeout of 15 s, which ends 10 s after cutTimeout, does not.
const lateReturn = 8 * time.Second

// heldContext has a deadline far away, and ends as by its deadline when the test closes done.
type heldContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
}

func (c *heldContext) Deadline() (time.Time, bool) { return c.deadline, true }

func (c *heldContext) Done() <-chan struct{} { return c.done }

func (c *heldContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// endsWhenHeld is a context that ends once the client has been let in at the silent address, where it holds its lock.
// It ends after 60 s all the same, so that a call that was never cut returns.
func endsWhenHeld(t *testing.T, g *cutter) context.Context {
	c := &heldContext{Context: context.Background(), deadline: time.Now().Add(time.Hour), done: make(chan struct{})}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for end := time.Now().Add(60 * time.Second); g.holds() == 0 && time.Now().Before(end); {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
		now := time.Now()
		g.ends.Store(&now)
		close(c.done)
	}()
	return c
}

// The connection is cut during the call and the next server says nothing: the client holds its lock, and the call
// returns at the end of its context all the same.
func TestCallsCutDuringTheCall(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	answering(t, b, silent)

	// send also checks that the mail is stored once when it is sent again with the Key of the error.
	send := func(to string) func(*testing.T, *cutter, *Endpoint, context.Context, string) {
		return func(t *testing.T, g *cutter, e *Endpoint, ctx context.Context, text string) {
			before := d.mails(t, to)
			_, err := e.Send(ctx, to, text, SendOptions{})
			stillHeld(t, g)
			key := uncertain(t, err, context.DeadlineExceeded)
			sendOK(t, openOK(t, a), to, text, SendOptions{Key: key})
			if n := d.mails(t, to) - before; n != 1 {
				t.Errorf("%d mails were stored, want 1", n)
			}
		}
	}
	who := func(t *testing.T, g *cutter, e *Endpoint, ctx context.Context, _ string) {
		_, err := e.Who(ctx)
		stillHeld(t, g)
		wantKind(t, err, ErrUnreachable)
		// The abandoned load still has the turn.
		if _, err := e.Who(within(t, time.Second)); err == nil ||
			!strings.Contains(err.Error(), "waited for another Who") {
			t.Errorf("a second Who: %v", err)
		}
	}
	ask := func(mayHave bool) func(*testing.T, *cutter, *Endpoint, context.Context, string) {
		return func(t *testing.T, g *cutter, e *Endpoint, ctx context.Context, _ string) {
			_, err := e.Ask(ctx, peer, "x")
			stillHeld(t, g)
			wantKind(t, err, ErrUnreachable)
			if strings.Contains(err.Error(), mayHaveIt) != mayHave {
				t.Errorf("%q: may the other side have the prompt: want %v", err, mayHave)
			}
		}
	}
	for _, c := range []struct {
		name, mark string
		// Ask keeps to no time limit of its own once it has read the record.
		onlyWithDeadline bool
		call             func(*testing.T, *cutter, *Endpoint, context.Context, string)
	}{
		// The record of the own address was read at Open: what is cut here is the publish.
		{name: "Send, the publish", mark: "HPUB", call: send(alice)},
		{name: "Send, the lookup", mark: "alice_dev_review", call: send(peer)},
		{name: "Who, the directory", mark: "$JS.API", call: who},
		{name: "Who, the answers", mark: "$SRV.INFO", call: who},
		{name: "Ask, the record", mark: "alice_dev_review", call: ask(false)},
		{name: "Ask, the discovery", mark: "$SRV.INFO", onlyWithDeadline: true, call: ask(false)},
		{name: "Ask, the prompt", mark: "PUB agents.prompt.", onlyWithDeadline: true, call: ask(true)},
	} {
		for _, deadline := range []bool{true, false} {
			if !deadline && c.onlyWithDeadline {
				continue
			}
			name := c.name + ", call_timeout"
			if deadline {
				name = c.name + ", a deadline"
			}
			t.Run(name, func(t *testing.T) {
				g := newCutter(t, d.env.URL)
				through := a
				through.Servers = g.urls
				through.openTimeout = time.Minute // the client's connect timeout: longer than any call here
				if !deadline {
					through.callTimeout = cutTimeout
				}
				e := openOK(t, through)
				t.Cleanup(func() { g.set(gateRefuses) }) // before Close, which waits for that lock
				ctx := context.Background()
				if deadline {
					ctx = endsWhenHeld(t, g)
				}
				g.mark.Store(&c.mark)
				if !deadline {
					end := time.Now().Add(cutTimeout)
					g.ends.Store(&end)
				}
				c.call(t, g, e, ctx, name)
				if g.mark.Load() != nil {
					t.Fatal("never cut")
				}
				g.set(gateRefuses)
				noneAbandoned(t)
			})
		}
	}
}

func quickly(t *testing.T, began time.Time) {
	t.Helper()
	if took := time.Since(began); took > time.Second {
		t.Errorf("took %v", took)
	}
}

// An answer that comes to a prompt that was given up does not change what Ask returned.
func TestPartialTakesNoMore(t *testing.T) {
	var p partial
	_, _ = io.WriteString(&p, "a")
	got := p.take()
	if _, err := io.WriteString(&p, "b"); err == nil || got != "a" || p.take() != "a" {
		t.Errorf("%q then %q, error %v", got, p.take(), err)
	}
}

// Once the connection was lost, it is never seen up again with the reconnect not yet counted.
func TestConnStateCountsBeforeUp(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	g := newGate(t, d.env.URL)
	a.Servers = []string{g.url}
	e := openOK(t, a)
	_, before := e.ep.ConnState()

	stop, bad := make(chan struct{}), make(chan bool, 1)
	go func() {
		lost, wrong := false, false
		for {
			down, n := e.ep.ConnState()
			lost = lost || down
			wrong = wrong || lost && !down && n == before
			select {
			case <-stop:
				bad <- wrong
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	g.set(gateRefuses)
	eventually(t, "down", e.ep.Down)
	g.set(gateOpen)
	eventually(t, "up", func() bool { return !e.ep.Down() })
	time.Sleep(10 * time.Millisecond)
	close(stop)
	if <-bad {
		t.Error("seen up after the loss with no reconnect counted")
	}
	if _, n := e.ep.ConnState(); n != before+1 {
		t.Errorf("%d reconnects, want %d", n, before+1)
	}
}

// The connection comes back to a server whose certificate is not trusted: the error says so, as Open's does.
func TestCallsAfterTLSFailure(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{TLS: true})
	a, _ := d.add(t, alice)
	d.add(t, peer)
	other := testenv.StartWith(t, testenv.Options{TLS: true}) // with a CA of its own

	var untrusted atomic.Bool
	a.Servers = []string{"tls://" + listen(t, func(c net.Conn) {
		to := d.env.URL
		if untrusted.Load() {
			to = other.URL
		}
		s, err := net.Dial("tcp", strings.TrimPrefix(to, "tls://"))
		if err != nil {
			_ = c.Close()
			return
		}
		t.Cleanup(func() { _ = s.Close() })
		go func() { _, _ = io.Copy(c, s); _ = c.Close() }()
		go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
		if !untrusted.Load() {
			go func() {
				for !untrusted.Load() {
					time.Sleep(10 * time.Millisecond)
				}
				_ = c.Close()
			}()
		}
	})}
	e := openOK(t, a)
	untrusted.Store(true)
	eventually(t, "the certificate is refused", func() bool {
		return endpoint.TLSFailure(e.ep.Disconnected()) != nil
	})

	const says = "the server's certificate is not trusted; set Options.CA"
	_, send := e.Send(within(t, time.Second), peer, "x", SendOptions{})
	_, who := e.Who(within(t, time.Second))
	_, ask := e.Ask(within(t, time.Second), peer, "x")
	for name, err := range map[string]error{"Send": send, "Who": who, "Ask": ask,
		"a send that was under way": e.sendError(nats.ErrReconnectBufExceeded),
		"a call that was under way": e.downDuring(context.DeadlineExceeded),
	} {
		if err == nil || !strings.Contains(err.Error(), says) || errors.Is(err, ErrUnreachable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// deafFrom is a proxy to the server that passes nothing on from the first write that holds mark.
func deafFrom(t *testing.T, url, mark string) string {
	t.Helper()
	return "nats://" + listen(t, func(c net.Conn) {
		s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
		if err != nil {
			_ = c.Close()
			return
		}
		t.Cleanup(func() { _ = s.Close() })
		go func() { _, _ = io.Copy(c, s) }()
		go func() {
			buf := make([]byte, 64<<10)
			for deaf := false; ; {
				n, err := c.Read(buf)
				if err != nil {
					_ = s.Close()
					return
				}
				if deaf = deaf || bytes.Contains(buf[:n], []byte(mark)); !deaf {
					_, _ = s.Write(buf[:n])
				}
			}
		}()
	})
}

// A server that let the client in has not refused it, also when Open fails afterwards.
func TestOpenSeveralServersAfterTheConnect(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	a.Servers = []string{deafFrom(t, d.env.URL, "$JS.API"), deafFrom(t, d.env.URL, "$JS.API")}
	err := openFails(t, within(t, 2*time.Second), a, ErrUnreachable)
	if strings.Contains(err.Error(), "another may have refused") {
		t.Errorf("%q", err)
	}
}

// muter finds its mark also when it arrives in pieces. The pieces go to its matcher, as TCP may join what is written.
func TestMuterSplitMark(t *testing.T) {
	var seek markSeeker
	for i, piece := range []string{"xa", "b", "c"} {
		if got, want := seek.found([]byte(piece), "abc"), i == 2; got != want {
			t.Errorf("after %q: found %v, want %v", piece, got, want)
		}
	}
}
