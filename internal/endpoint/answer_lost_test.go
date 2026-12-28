package endpoint

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// cutter is a proxy that can break its connections: once when the client sends a line holding trap, which is
// swallowed, or for as long as it is down. While down nothing listens, so a try to connect is refused: nats.go counts
// one that is accepted and closed as a reconnect. Once stalled it stays connected and passes nothing on, either way.
type cutter struct {
	t      *testing.T
	url    string
	addr   string
	server string
	ln     net.Listener // nil while down
	mu     sync.Mutex
	trap   string
	conns  []net.Conn
	cut    chan struct{} // closed when the trap broke the connection
	// stalled, and held: what the client sent since.
	stalled bool
	held    bytes.Buffer
	// paused: nothing the client sends reaches the server until it is closed.
	paused chan struct{}
	// lose: the next HPUB holding it is dropped, and the connection breaks at the PING after it.
	lose string
}

// gate is the way back to the client, shut while the proxy is stalled.
type gate struct {
	p *cutter
	w io.Writer
}

func (g gate) Write(b []byte) (int, error) {
	g.p.mu.Lock()
	stalled := g.p.stalled
	g.p.mu.Unlock()
	if stalled {
		return len(b), nil
	}
	return g.w.Write(b)
}

func (p *cutter) stall() { p.mu.Lock(); p.stalled = true; p.mu.Unlock() }

func (p *cutter) kept() string { p.mu.Lock(); defer p.mu.Unlock(); return p.held.String() }

func newCutter(t *testing.T, url string) *cutter {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutter{t: t, url: "nats://" + ln.Addr().String(), addr: ln.Addr().String(),
		server: strings.TrimPrefix(url, "nats://"), ln: ln, cut: make(chan struct{})}
	t.Cleanup(func() { p.setDown(true) })
	go p.accept(ln)
	return p
}

func (p *cutter) accept(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s, err := net.Dial("tcp", p.server)
		p.mu.Lock()
		if err != nil || p.ln != ln { // no server, or down since it was accepted
			p.mu.Unlock()
			_ = c.Close()
			if err == nil {
				_ = s.Close()
			}
			continue
		}
		p.conns = append(p.conns, c, s)
		p.mu.Unlock()
		go func() { _, _ = io.Copy(gate{p, c}, s); _ = c.Close() }()
		go p.upstream(c, s)
	}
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
		stalled, paused := p.stalled, p.paused
		if stalled {
			p.held.Write(line)
		}
		lost := 0
		if p.lose != "" && bytes.HasPrefix(line, []byte("HPUB ")) && bytes.Contains(line, []byte(p.lose)) {
			f := bytes.Fields(line)
			lost, _ = strconv.Atoi(string(f[len(f)-1]))
			p.lose, p.trap = "", "PING"
		}
		p.mu.Unlock()
		if lost > 0 {
			if _, err := io.CopyN(io.Discard, r, int64(lost)+2); err != nil {
				return
			}
			continue
		}
		if paused != nil {
			<-paused
		}
		if hit {
			_, _ = c.Close(), s.Close()
			close(p.cut)
			return
		}
		if stalled {
			line = nil
		}
		if _, werr := s.Write(line); err != nil || werr != nil {
			return
		}
	}
}

// pause holds what the client sends until the returned function is called.
func (p *cutter) pause() (resume func()) {
	c := make(chan struct{})
	p.mu.Lock()
	p.paused = c
	p.mu.Unlock()
	return sync.OnceFunc(func() {
		p.mu.Lock()
		p.paused = nil
		p.mu.Unlock()
		close(c)
	})
}

func (p *cutter) swallow(at string) { p.mu.Lock(); p.trap = at; p.mu.Unlock() }

// setDown true breaks every connection and takes no new one until setDown false.
func (p *cutter) setDown(down bool) {
	p.t.Helper()
	if !down {
		p.listen()
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ln != nil { // first, so that no try after the cut is accepted
		_ = p.ln.Close()
		p.ln = nil
	}
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

func (p *cutter) listen() {
	p.t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		ln, err := net.Listen("tcp", p.addr)
		if err == nil {
			p.mu.Lock()
			p.ln = ln
			p.mu.Unlock()
			go p.accept(ln)
			return
		}
		if time.Now().After(end) {
			p.t.Fatal(err)
		}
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

// anew makes nc's connection, broken or not, come up again now and waits for it. It may drop one that has just come
// back, so it is not for a client that may still be sending what it kept: that one is left to back.
func anew(t *testing.T, nc *nats.Conn, was uint64) {
	t.Helper()
	_ = nc.ForceReconnect()
	back(t, nc, was)
}

// back waits until nc is connected, and has been made anew since it had been so was times.
func back(t *testing.T, nc *nats.Conn, was uint64) {
	t.Helper()
	pollFor(t, "a new connection", func() bool { return nc.Stats().Reconnects > was && nc.IsConnected() })
}

// asked is a prompt under way from b, directly connected, to a, which is connected through a cutter.
type asked struct {
	a     *Endpoint
	proxy *cutter
	id    string
	out   answerBuf
	err   chan error
	wire  *nats.Subscription // the reply subject, watched beside the asker
	stop  context.CancelFunc // ends the asker's wait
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
	q.stop = pcancel
	go func() { q.err <- b.Prompt(pctx, mustSubj(taddr("a")).Prompt, "ping", &q.out) }()
	select {
	case p := <-got:
		q.id = p.RequestID
	case <-time.After(20 * time.Second):
		t.Fatal("no prompt")
	}
	a.svc().mu.Lock()
	reply := a.svc().prompts[q.id].reply
	a.svc().mu.Unlock()
	nc := f.e.Conn(t, f.cfg("b").Creds)
	if q.wire, err = nc.SubscribeSync(reply); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(nc.Flush(), nc.LastError()); err != nil {
		t.Fatal(err)
	}
	return q
}

func emptyEnd(m *nats.Msg) bool { return len(m.Data) == 0 && len(m.Header) == 0 }

func (q *asked) wantWhole(t *testing.T, want string) {
	t.Helper()
	if err := <-q.err; err != nil || q.out.String() != want {
		t.Errorf("asker got %q, %v; want %q whole", q.out.String(), err, want)
	}
}

// wantUnconfirmed wants the asker to have got text and then the 503, and the empty end to follow it on the wire.
func (q *asked) wantUnconfirmed(t *testing.T, text string) {
	t.Helper()
	err := <-q.err
	var refused *PromptRefusedError
	if !errors.As(err, &refused) || refused.Code != "503" ||
		refused.Desc != "the answer could not be confirmed as sent; it may be missing. "+
			"The other side has the prompt and may have acted on it" {
		t.Errorf("asker got %q, error %v; want the 503 end", q.out.String(), err)
	}
	if q.out.String() != text {
		t.Errorf("asker got the text %q, want %q", q.out.String(), text)
	}
	for {
		m, err := q.wire.NextMsg(5 * time.Second)
		if err != nil {
			t.Fatalf("no 503 on the reply subject: %v", err)
		}
		if m.Header.Get("Nats-Service-Error-Code") == "503" {
			break
		}
	}
	if m, err := q.wire.NextMsg(5 * time.Second); err != nil || !emptyEnd(m) {
		t.Errorf("after the 503: %v, %v; want the empty end", m, err)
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
	q.wantUnconfirmed(t, "second")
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
	back(t, q.a.nc, was)
	q.wantUnconfirmed(t, "second")
	// The 503 and the end are both kept while cut off, so the text claims no more than it did.
	if last == nil || !strings.HasSuffix(last.Error(), "; the prompt has ended") {
		t.Errorf("Reply: %v", last)
	}
}

func TestAnswerWholeLostWithTheConnection(t *testing.T) {
	q := ask(t)
	was := q.a.nc.Stats().Reconnects
	var once sync.Once
	hook := func() {
		once.Do(func() {
			<-q.proxy.cut
			anew(t, q.a.nc, was)
		})
	}
	answerSentFn.Store(&hook)
	t.Cleanup(func() { answerSentFn.Store(nil) })
	q.proxy.swallow("LOSTPART")
	err := q.a.Reply(q.id, "LOSTPART", true)
	q.wantUnconfirmed(t, "")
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
	if err := q.a.Reply(q.id, "all ", false); err != nil {
		t.Error(err)
	}
	if err := q.a.Reply(q.id, "of it", true); err != nil {
		t.Error(err)
	}
	q.proxy.setDown(false)
	back(t, q.a.nc, was)
	q.wantWhole(t, "all of it")
}

// The part is kept while cut off, and lost with the first connection that comes up.
func TestAnswerKeptPartLostWithTheNextConnection(t *testing.T) {
	q := ask(t)
	was := q.a.nc.Stats().Reconnects
	q.proxy.setDown(true)
	pollFor(t, "serve cut off", func() bool { return !q.a.nc.IsConnected() })
	if err := q.a.Reply(q.id, "LOSTPART ", false); err != nil {
		t.Error(err)
	}
	q.proxy.swallow("LOSTPART")
	q.proxy.setDown(false)
	select {
	case <-q.proxy.cut:
	case <-time.After(20 * time.Second):
		t.Fatal("the kept part did not go out")
	}
	anew(t, q.a.nc, was+1)
	last := q.a.Reply(q.id, "second", true)
	q.wantUnconfirmed(t, "second")
	if last == nil {
		t.Error("Reply said nothing")
	}
}

// The next Reply confirms the kept part, so a later reconnect does not put it in doubt.
func TestAnswerKeptPartConfirmedByTheNextReply(t *testing.T) {
	q := ask(t)
	was := q.a.nc.Stats().Reconnects
	q.proxy.setDown(true)
	pollFor(t, "serve cut off", func() bool { return !q.a.nc.IsConnected() })
	if err := q.a.Reply(q.id, "one ", false); err != nil {
		t.Error(err)
	}
	q.proxy.setDown(false)
	back(t, q.a.nc, was)
	if err := q.a.Reply(q.id, "two ", false); err != nil {
		t.Error(err)
	}
	pollFor(t, "the two parts", func() bool { return q.out.String() == "one two " })
	anew(t, q.a.nc, q.a.nc.Stats().Reconnects)
	if err := q.a.Reply(q.id, "three", true); err != nil {
		t.Error(err)
	}
	q.wantWhole(t, "one two three")
}

func TestAnswerErrorEndLostSendsNoEmptyEnd(t *testing.T) {
	q := ask(t)
	_ = q.losePart(t)
	was := q.a.nc.Stats().Reconnects
	cut := make(chan struct{})
	q.proxy.mu.Lock()
	q.proxy.cut = cut
	q.proxy.mu.Unlock()
	calls := 0
	hook := func() {
		if calls++; calls == 2 { // the 503 is published
			<-cut
			anew(t, q.a.nc, was)
		}
	}
	answerSentFn.Store(&hook)
	t.Cleanup(func() { answerSentFn.Store(nil) })
	q.proxy.swallow("Nats-Service-Error")
	err := q.a.Reply(q.id, "second", true)
	if err == nil || err.Error() != noConfirmedEnd {
		t.Errorf("Reply: %v, want %q", err, noConfirmedEnd)
	}
	if err := q.a.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	for {
		m, err := q.wire.NextMsg(time.Second)
		if err != nil {
			break
		}
		if emptyEnd(m) {
			t.Error("the empty end arrived without the 503 before it")
		}
	}
	q.stop()
	<-q.err
}

const noConfirmedEnd = "mash: the answer could not be confirmed as sent; it may be missing; " +
	"the prompt has ended without a confirmed end"

// The server takes nothing any more on a connection that stays up: Reply waits one limit for the chunk and the 503
// together, says that the end was not confirmed, and publishes no empty end.
func TestAnswerStalledServerWaitsOneLimit(t *testing.T) {
	old := answerFlushLimit
	answerFlushLimit = 2 * time.Second
	t.Cleanup(func() { answerFlushLimit = old })
	q := ask(t)
	q.proxy.stall()
	start := time.Now()
	err := q.a.Reply(q.id, "all of it", true)
	if d := time.Since(start); d < answerFlushLimit || d > answerFlushLimit*3/2 {
		t.Errorf("Reply took %v, want about one limit of %v", d, answerFlushLimit)
	}
	if err == nil || err.Error() != noConfirmedEnd {
		t.Errorf("Reply: %v, want %q", err, noConfirmedEnd)
	}
	_ = q.a.nc.FlushTimeout(100 * time.Millisecond) // writes out whatever is still buffered
	pollFor(t, "the 503", func() bool { return strings.Contains(q.proxy.kept(), "Nats-Service-Error-Code: 503") })
	time.Sleep(200 * time.Millisecond)
	if strings.Contains(q.proxy.kept(), "PUB "+q.wire.Subject+" 0\r\n") {
		t.Errorf("the empty end was published: %q", q.proxy.kept())
	}
	q.stop()
	<-q.err
}

// The last chunk fills what the client keeps while cut off, so the empty end after it cannot be published.
func TestAnswerEmptyEndNotPublished(t *testing.T) {
	q := ask(t)
	q.proxy.setDown(true)
	pollFor(t, "serve cut off", func() bool { return !q.a.nc.IsConnected() })
	const step = 800_000
	room := func() int {
		n, err := q.a.nc.Buffered()
		if err != nil {
			t.Fatal(err)
		}
		return nats.DefaultReconnectBufSize - n
	}
	for room() > step+1000 {
		if err := q.a.Reply(q.id, strings.Repeat("x", step), false); err != nil {
			t.Fatal(err)
		}
	}
	err := q.a.Reply(q.id, strings.Repeat("x", room()), true)
	if !errors.Is(err, nats.ErrReconnectBufExceeded) || !strings.HasPrefix(err.Error(), "mash: the end of the answer was not sent") {
		t.Errorf("Reply: %v", err)
	}
	if err := q.a.Reply(q.id, "more", true); err == nil || !strings.Contains(err.Error(), "no open prompt") {
		t.Errorf("Reply after the end: %v", err)
	}
	q.stop()
	<-q.err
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
// Reply has to be called within that timeout, so it is not a short one.
func TestAnswerTimeoutDuringTheFlush(t *testing.T) {
	oldT := PromptTimeout
	PromptTimeout = 5 * time.Second
	t.Cleanup(func() { PromptTimeout = oldT })
	oldF := answerFlushLimit
	answerFlushLimit = 3 * PromptTimeout // the sleep in the hook counts against it
	t.Cleanup(func() { answerFlushLimit = oldF })
	q := ask(t)
	hook := func() { time.Sleep(PromptTimeout) }
	answerSentFn.Store(&hook)
	t.Cleanup(func() { answerSentFn.Store(nil) })
	if err := q.a.Reply(q.id, "in time", true); err != nil {
		t.Error(err)
	}
	q.wantWhole(t, "in time")
}

// prompted is AnswerPrompt of q's prompt with a ctx that lasts d.
func (q *asked) prompted(t *testing.T, d time.Duration, text string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return q.a.AnswerPrompt(ctx, q.id, text)
}

// The answer goes with the connection, and the 503 is lost before the next one breaks: the asker gets no plain end.
func TestAnswerPromptErrorEndLostSendsNoEmptyEnd(t *testing.T) {
	q := ask(t)
	was := q.a.nc.Stats().Reconnects
	cut := q.proxy.cut
	var once sync.Once
	hook := func() {
		once.Do(func() {
			<-cut
			anew(t, q.a.nc, was)
			q.proxy.mu.Lock()
			q.proxy.cut, q.proxy.lose = make(chan struct{}), q.wire.Subject
			q.proxy.mu.Unlock()
		})
	}
	answerSentFn.Store(&hook)
	t.Cleanup(func() { answerSentFn.Store(nil) })
	q.proxy.swallow("LOSTPART")
	if err := q.prompted(t, 20*time.Second, "LOSTPART"); err == nil {
		t.Error("AnswerPrompt said nothing")
	}
	pollFor(t, "the end beside the answer", func() bool { return q.a.svc().waits.Load() == 0 })
	// An empty end that the client kept goes out only when it has connected again, so that comes first.
	q.proxy.mu.Lock()
	cut = q.proxy.cut
	q.proxy.mu.Unlock()
	_ = q.a.nc.FlushTimeout(time.Second)
	select {
	case <-cut:
	case <-time.After(20 * time.Second):
		t.Fatal("the connection did not break again")
	}
	back(t, q.a.nc, was+1)
	if err := q.a.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if m, err := q.wire.NextMsg(time.Second); err == nil {
		t.Errorf("on the reply subject: header %v, data %q; want nothing", m.Header, m.Data)
	}
	select {
	case err := <-q.err:
		t.Errorf("the asker's prompt ended: %q, %v", q.out.String(), err)
	default:
		q.stop()
		<-q.err
	}
}

// ctx ends while the server is silent: AnswerPrompt returns with it, and the asker gets the 503 and then the end once
// the server answers again.
func TestAnswerPromptSilentServerThenEnd(t *testing.T) {
	setVar(t, &answerFlushLimit, 20*time.Second)
	q := ask(t)
	resume := q.proxy.pause()
	t.Cleanup(resume)
	start := time.Now()
	err := q.prompted(t, 500*time.Millisecond, "all of it")
	if d := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || d > 2*time.Second {
		t.Errorf("AnswerPrompt: %v after %v", err, d)
	}
	resume()
	q.wantUnconfirmed(t, "all of it")
}

// Close right after does not wait for the server's silence to end.
func TestAnswerPromptThenCloseWithASilentServer(t *testing.T) {
	setVar(t, &answerFlushLimit, time.Minute)
	q := ask(t)
	resume := q.proxy.pause()
	t.Cleanup(resume)
	if err := q.prompted(t, 500*time.Millisecond, "all of it"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("AnswerPrompt: %v", err)
	}
	within(t, 20*time.Second, "Close", q.a.Close)
	q.stop()
	<-q.err
}
