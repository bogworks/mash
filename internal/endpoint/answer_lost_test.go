package endpoint

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// cutter is a proxy that can break its connections: once when the client sends a line holding trap, which is
// swallowed, or for as long as it is down.
type cutter struct {
	url   string
	mu    sync.Mutex
	trap  string
	down  bool
	conns []net.Conn
	cut   chan struct{} // closed when the trap broke the connection
}

func newCutter(t *testing.T, url string) *cutter {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutter{url: "nats://" + ln.Addr().String(), cut: make(chan struct{})}
	t.Cleanup(func() { _ = ln.Close(); p.setDown(true) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
			p.mu.Lock()
			if err != nil || p.down {
				p.mu.Unlock()
				_ = c.Close()
				if err == nil {
					_ = s.Close()
				}
				continue
			}
			p.conns = append(p.conns, c, s)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(c, s); _ = c.Close() }()
			go p.upstream(c, s)
		}
	}()
	return p
}

func (p *cutter) upstream(c, s net.Conn) {
	defer func() { _, _ = c.Close(), s.Close() }()
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadBytes('\n')
		p.mu.Lock()
		hit := p.trap != "" && bytes.Contains(line, []byte(p.trap))
		if hit {
			p.trap = ""
		}
		p.mu.Unlock()
		if hit {
			_, _ = c.Close(), s.Close()
			close(p.cut)
			return
		}
		if _, werr := s.Write(line); err != nil || werr != nil {
			return
		}
	}
}

func (p *cutter) swallow(at string) { p.mu.Lock(); p.trap = at; p.mu.Unlock() }

// setDown true breaks every connection and takes no new one until setDown false.
func (p *cutter) setDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.conns = nil
	}
}

type answerBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (a *answerBuf) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.b.Write(p)
}
func (a *answerBuf) String() string { a.mu.Lock(); defer a.mu.Unlock(); return a.b.String() }

func pollFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("timed out waiting for %s", what)
			return
		}
	}
}

// anew makes nc's connection, broken or not, come up again now and waits for it.
func anew(t *testing.T, nc *nats.Conn, was uint64) {
	t.Helper()
	_ = nc.ForceReconnect()
	pollFor(t, "a new connection", func() bool { return nc.Stats().Reconnects > was && nc.IsConnected() })
}

// asked is a prompt under way from b, directly connected, to a, which is connected through a cutter.
type asked struct {
	a     *Endpoint
	proxy *cutter
	id    string
	out   answerBuf
	err   chan error
}

func ask(t *testing.T) *asked {
	t.Helper()
	f := newFixture(t, "a", "b")
	q := &asked{proxy: newCutter(t, f.e.URL), err: make(chan error, 1)}
	cfg := f.cfg("a")
	cfg.URL = q.proxy.url
	ctx, cancel := context.WithCancel(context.Background())
	a, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan PromptEvent, 1)
	if err := a.StartService(ctx, func(p PromptEvent) { got <- p }); err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	done := make(chan struct{})
	go func() { _ = a.Run(ctx, ev.deliver); close(done) }()
	t.Cleanup(func() { cancel(); <-done; a.Close() })
	q.a = a
	b := f.client(t, "b")
	pctx, pcancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(pcancel)
	go func() { q.err <- b.Prompt(pctx, mustSubj(taddr("a")).Prompt, "ping", &q.out) }()
	select {
	case p := <-got:
		q.id = p.RequestID
	case <-time.After(20 * time.Second):
		t.Fatal("no prompt")
	}
	return q
}

func (q *asked) wantWhole(t *testing.T, want string) {
	t.Helper()
	if err := <-q.err; err != nil || q.out.String() != want {
		t.Errorf("asker got %q, %v; want %q whole", q.out.String(), err, want)
	}
}

func (q *asked) wantUnconfirmed(t *testing.T) {
	t.Helper()
	err := <-q.err
	var refused *PromptRefusedError
	if !errors.As(err, &refused) || refused.Code != "503" ||
		refused.Desc != "the answer could not be confirmed as sent; it may be missing" {
		t.Errorf("asker got %q, error %v; want the 503 end", q.out.String(), err)
	}
}

// losePart sends a part of the answer that goes with the connection, and waits for the new one.
func (q *asked) losePart(t *testing.T) error {
	t.Helper()
	was := q.a.nc.Stats().Reconnects
	q.proxy.swallow("LOSTPART")
	err := q.a.Reply(q.id, "LOSTPART ", false)
	<-q.proxy.cut
	anew(t, q.a.nc, was)
	return err
}

func TestAnswerPartLostWithTheConnection(t *testing.T) {
	q := ask(t)
	part := q.losePart(t)
	last := q.a.Reply(q.id, "second", true)
	q.wantUnconfirmed(t)
	if part == nil || last == nil {
		t.Errorf("Reply said nothing: part %v, last %v", part, last)
	}
}

func TestAnswerPartLostThenEndedWhileCutOff(t *testing.T) {
	q := ask(t)
	_ = q.losePart(t)
	was := q.a.nc.Stats().Reconnects
	q.proxy.setDown(true)
	pollFor(t, "serve cut off", func() bool { return !q.a.nc.IsConnected() })
	last := q.a.Reply(q.id, "second", true)
	q.proxy.setDown(false)
	anew(t, q.a.nc, was)
	q.wantUnconfirmed(t)
	if last == nil {
		t.Error("Reply said nothing")
	}
}

func TestAnswerWholeLostWithTheConnection(t *testing.T) {
	q := ask(t)
	was := q.a.nc.Stats().Reconnects
	hook := func() {
		<-q.proxy.cut
		anew(t, q.a.nc, was)
	}
	answerSentHook.Store(&hook)
	t.Cleanup(func() { answerSentHook.Store(nil) })
	q.proxy.swallow("LOSTPART")
	err := q.a.Reply(q.id, "LOSTPART", true)
	q.wantUnconfirmed(t)
	if err == nil {
		t.Error("Reply said nothing")
	}
}

func TestAnswerPartArrivedBeforeAReconnect(t *testing.T) {
	q := ask(t)
	if err := q.a.Reply(q.id, "one ", false); err != nil {
		t.Fatal(err)
	}
	pollFor(t, "the first part", func() bool { return q.out.String() == "one " })
	anew(t, q.a.nc, q.a.nc.Stats().Reconnects)
	if err := q.a.Reply(q.id, "two", true); err != nil {
		t.Error(err)
	}
	q.wantWhole(t, "one two")
}

func TestAnswerWhileCutOffArrivesLater(t *testing.T) {
	q := ask(t)
	was := q.a.nc.Stats().Reconnects
	q.proxy.setDown(true)
	pollFor(t, "serve cut off", func() bool { return !q.a.nc.IsConnected() })
	if err := q.a.Reply(q.id, "all of it", true); err != nil {
		t.Error(err)
	}
	q.proxy.setDown(false)
	anew(t, q.a.nc, was)
	q.wantWhole(t, "all of it")
}

func TestAnswerOverMaxPayloadLeavesThePromptOpen(t *testing.T) {
	q := ask(t)
	big := strings.Repeat("x", 2<<20)
	for _, done := range []bool{false, true} {
		if err := q.a.Reply(q.id, big, done); !errors.Is(err, nats.ErrMaxPayload) || !strings.HasPrefix(err.Error(), "mash: ") {
			t.Errorf("done=%v: Reply: %v", done, err)
		}
	}
	if err := q.a.Reply(q.id, "short", true); err != nil {
		t.Error(err)
	}
	q.wantWhole(t, "short")
}

// The prompt's timeout passes while the last chunk is being confirmed: the prompt still ends once, without the 500.
func TestAnswerTimeoutDuringTheFlush(t *testing.T) {
	oldT := PromptTimeout
	PromptTimeout = 500 * time.Millisecond
	t.Cleanup(func() { PromptTimeout = oldT })
	q := ask(t)
	hook := func() { time.Sleep(2 * PromptTimeout) }
	answerSentHook.Store(&hook)
	t.Cleanup(func() { answerSentHook.Store(nil) })
	if err := q.a.Reply(q.id, "in time", true); err != nil {
		t.Error(err)
	}
	q.wantWhole(t, "in time")
}
