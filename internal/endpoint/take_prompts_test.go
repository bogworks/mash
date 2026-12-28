package endpoint

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
)

// askedOnce sends a prompt from b to a and returns what comes of it.
func askedOnce(t *testing.T, b *Endpoint, text string) <-chan struct {
	out string
	err error
} {
	t.Helper()
	got := make(chan struct {
		out string
		err error
	}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	go func() {
		var out bytes.Buffer
		err := Prompt(ctx, b.Conn(), b.Identity(), b.Key(), mustSubj(taddr("a")).Prompt, text, &out)
		got <- struct {
			out string
			err error
		}{out.String(), err}
	}()
	return got
}

// taking is a running service of a that was started without a handler, the asker b and, after TakePrompts, the prompts.
func taking(t *testing.T) (a, b *Endpoint, prompts <-chan PromptEvent) {
	t.Helper()
	f := newFixture(t, "a", "b")
	a = f.client(t, "a")
	ctx := context.Background()
	if err := a.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.LoadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
		t.Fatal(err)
	}
	b = f.client(t, "b")
	var refused *PromptRefusedError
	if r := <-askedOnce(t, b, "early"); !errors.As(r.err, &refused) || refused.Code != "503" {
		t.Fatalf("before TakePrompts: %q %v", r.out, r.err)
	}
	got := make(chan PromptEvent, 4)
	a.TakePrompts(func(p PromptEvent) { got <- p })
	return a, b, got
}

func isDone(p PromptEvent) bool {
	select {
	case <-p.Done:
		return true
	default:
		return false
	}
}

func TestPromptTakenByARunningServiceAndAnswered(t *testing.T) {
	a, b, prompts := taking(t)
	res := askedOnce(t, b, "ping")
	p := <-prompts
	if p.Text != "ping" || p.From != tkey("b") || p.Trust != sap.TrustVerified || isDone(p) {
		t.Fatalf("event %+v, done %v", p, isDone(p))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Six bytes a character once escaped: the text fits, the chunk does not.
	text := strings.Repeat("<", int(a.nc.MaxPayload()/5))
	var large *AnswerTooLargeError
	if err := a.AnswerPrompt(ctx, p.RequestID, text); !errors.As(err, &large) || large.Limit != a.nc.MaxPayload() ||
		large.Size <= large.Limit || isDone(p) {
		t.Fatalf("too large: %v, done %v", err, isDone(p))
	}
	if err := a.AnswerPrompt(ctx, p.RequestID, "pong"); err != nil {
		t.Fatal(err)
	}
	if !isDone(p) {
		t.Error("not done after the answer")
	}
	if r := <-res; r.err != nil || r.out != "pong" {
		t.Fatalf("asker: %q %v", r.out, r.err)
	}
	var gone *NoOpenPromptError
	err := a.AnswerPrompt(ctx, p.RequestID, "again")
	if !errors.As(err, &gone) || err.Error() != a.Reply(p.RequestID, "again", true).Error() {
		t.Fatalf("twice: %v", err)
	}
}

func TestPromptAnsweredByOneOfSeveralAtOnce(t *testing.T) {
	a, b, prompts := taking(t)
	res := askedOnce(t, b, "ping")
	p := <-prompts
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	errs := make(chan error, 16)
	start := make(chan struct{})
	for range cap(errs) {
		go func() { <-start; errs <- a.AnswerPrompt(ctx, p.RequestID, "pong") }()
	}
	close(start)
	sent := 0
	for range cap(errs) {
		var gone *NoOpenPromptError
		if err := <-errs; err == nil {
			sent++
		} else if !errors.As(err, &gone) {
			t.Error(err)
		}
	}
	if r := <-res; sent != 1 || r.err != nil || r.out != "pong" {
		t.Fatalf("%d sent, asker: %q %v", sent, r.out, r.err)
	}
}

func TestPromptRefusePrompt(t *testing.T) {
	a, b, prompts := taking(t)
	res := askedOnce(t, b, "ping")
	p := <-prompts
	a.RefusePrompt(p.RequestID, "not today")
	var refused *PromptRefusedError
	if r := <-res; !errors.As(r.err, &refused) || refused.Code != "503" || refused.Desc != "not today" {
		t.Fatalf("asker: %q %v", r.out, r.err)
	}
	if !isDone(p) || a.svc().open(p.RequestID) != nil {
		t.Errorf("done %v, still held %v", isDone(p), a.svc().open(p.RequestID) != nil)
	}
}

func TestPromptAnswerThatCannotBePublished(t *testing.T) {
	a, b, prompts := taking(t)
	askedOnce(t, b, "ping")
	p := <-prompts
	a.nc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := a.AnswerPrompt(ctx, p.RequestID, "pong")
	if !errors.Is(err, nats.ErrConnectionClosed) || !errors.Is(err, ErrAnswerNotSent) {
		t.Fatalf("got %v", err)
	}
	if isDone(p) {
		t.Error("the prompt ended though nothing was sent")
	}
}

func TestPromptAnswerWithAnEndedContextIsNotSent(t *testing.T) {
	a, b, prompts := taking(t)
	res := askedOnce(t, b, "ping")
	p := <-prompts
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	err := a.AnswerPrompt(ended, p.RequestID, "first")
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrAnswerNotSent) || isDone(p) {
		t.Fatalf("got %v, done %v", err, isDone(p))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.AnswerPrompt(ctx, p.RequestID, "second"); err != nil {
		t.Fatal(err)
	}
	if r := <-res; r.err != nil || r.out != "second" {
		t.Errorf("asker: %q %v", r.out, r.err)
	}
}

// The context ends while the call waits to register for a refusal: nothing is published.
func TestPromptAnswerWhoseContextEndsInTheRegister(t *testing.T) {
	a, b, prompts := taking(t)
	res := askedOnce(t, b, "ping")
	p := <-prompts
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.refusals.mu.Lock()
	unlock := sync.OnceFunc(a.refusals.mu.Unlock)
	defer unlock()
	out := make(chan error, 1)
	go func() { out <- a.AnswerPrompt(ctx, p.RequestID, "first") }()
	pollFor(t, "the wait for the lock", func() bool {
		buf := make([]byte, 1<<20)
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, "(*refusals).register(") && strings.Contains(g, "(*Mutex).Lock(") {
				return true
			}
		}
		return false
	})
	cancel()
	unlock()
	if err := <-out; !errors.Is(err, context.Canceled) || !errors.Is(err, ErrAnswerNotSent) || isDone(p) {
		t.Fatalf("got %v, done %v", err, isDone(p))
	}
	if n := a.refusals.pending(); n != 0 {
		t.Errorf("%d waiters", n)
	}
	again, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if err := a.AnswerPrompt(again, p.RequestID, "second"); err != nil {
		t.Fatal(err)
	}
	if r := <-res; r.err != nil || r.out != "second" {
		t.Errorf("asker: %q %v", r.out, r.err)
	}
}

// The caller and the call each take the answer first once.
func TestPromptAnswerTakenFirst(t *testing.T) {
	a, b, prompts := taking(t)
	res := askedOnce(t, b, "ping")
	p := <-prompts
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var taken atomic.Bool
	hook := func() {
		if !taken.CompareAndSwap(false, true) {
			t.Error("taken before the publish")
		}
	}
	answerCheckedFn.Store(&hook)
	t.Cleanup(func() { answerCheckedFn.Store(nil) })
	err := a.AnswerPromptUnless(ctx, p.RequestID, "given-up", &taken)
	if !errors.Is(err, ErrAnswerNotSent) || isDone(p) || a.refusals.pending() != 0 {
		t.Fatalf("got %v, done %v, %d waiters", err, isDone(p), a.refusals.pending())
	}
	answerCheckedFn.Store(nil)
	var second atomic.Bool
	if err := a.AnswerPromptUnless(ctx, p.RequestID, "second", &second); err != nil {
		t.Fatal(err)
	}
	if second.CompareAndSwap(false, true) {
		t.Error("the answer was published and not taken")
	}
	if r := <-res; r.err != nil || r.out != "second" {
		t.Errorf("asker: %q %v", r.out, r.err)
	}
}

// markSeeker finds a mark in a stream that is read in chunks: the mark may be split between them.
type markSeeker struct{ tail []byte } // the end of the chunks before

func (m *markSeeker) found(chunk []byte, mark string) bool {
	got := append(m.tail, chunk...)
	m.tail = append([]byte(nil), got[max(0, len(got)-len(mark)+1):]...)
	return bytes.Contains(got, []byte(mark))
}

// dropping is a proxy that drops the first connection, without passing it on, at a piece that holds mark.
func dropping(t *testing.T, url, mark string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var dropped atomic.Bool
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
			if err != nil {
				_ = c.Close()
				continue
			}
			go func() { _, _ = io.Copy(c, s); _ = c.Close() }()
			go func() {
				defer func() { _ = c.Close(); _ = s.Close() }()
				buf := make([]byte, 64<<10)
				var seek markSeeker
				for {
					n, err := c.Read(buf)
					if seek.found(buf[:n], mark) && dropped.CompareAndSwap(false, true) {
						return
					}
					if _, werr := s.Write(buf[:n]); err != nil || werr != nil {
						return
					}
				}
			}()
		}
	}()
	return "nats://" + l.Addr().String()
}

// The answer goes down with its connection before the flush starts: the flush on the next one succeeds, and nil would
// be untrue.
func TestPromptAnswerLostBeforeTheFlush(t *testing.T) {
	f := newFixture(t, "a", "b")
	cfg := f.cfg("a")
	cfg.URL = dropping(t, cfg.URL, "the-lost-answer")
	a, err := OpenClient(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := a.LoadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	got := make(chan PromptEvent, 1)
	a.TakePrompts(func(p PromptEvent) { got <- p })
	if err := a.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
		t.Fatal(err)
	}
	res := askedOnce(t, f.client(t, "b"), "ping")
	p := <-got
	was := a.nc.Stats().Reconnects
	hook := func() {
		for a.nc.Stats().Reconnects == was && ctx.Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	answerSentFn.Store(&hook)
	t.Cleanup(func() { answerSentFn.Store(nil) })
	if err := a.AnswerPrompt(ctx, p.RequestID, "the-lost-answer"); !errors.Is(err, nats.ErrDisconnected) {
		t.Fatalf("got %v", err)
	}
	unconfirmed(t, (<-res).err)
	if !isDone(p) {
		t.Error("the prompt is still open")
	}
}

// unconfirmed checks that the asker was told, and did not take the answer for complete.
func unconfirmed(t *testing.T, err error) {
	t.Helper()
	var refused *PromptRefusedError
	if !errors.As(err, &refused) || refused.Code != "503" || refused.Desc != answerUnconfirmedAsker {
		t.Errorf("asker: %v", err)
	}
}

// The context ends while the first flush waits: no plain terminator.
func TestPromptAnswerWhoseContextEndsInTheFlush(t *testing.T) {
	f := newFixture(t, "a", "b")
	proxy := newPausing(t, f.e.URL)
	cfg := f.cfg("a")
	cfg.URL = proxy.url
	a, err := OpenClient(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	t.Cleanup(proxy.resume) // before a.Close, should the test end early
	if err := a.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.LoadDirectory(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := make(chan PromptEvent, 1)
	a.TakePrompts(func(p PromptEvent) { got <- p })
	if err := a.StartServiceAs(context.Background(), Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
		t.Fatal(err)
	}
	res := askedOnce(t, f.client(t, "b"), "ping")
	p := <-got
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Held first, so the server's PONG cannot come before the context ends: with both there, the flush may take either.
	hook := sync.OnceFunc(func() {
		proxy.hold()
		cancel()
	})
	answerSentFn.Store(&hook)
	t.Cleanup(func() { answerSentFn.Store(nil) })
	if err := a.AnswerPrompt(ctx, p.RequestID, "pong"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	proxy.resume()
	unconfirmed(t, (<-res).err)
}

// refusedAnswerer is a, which the server does not let publish to b, with a prompt from b to answer.
// Each before is called with a while nothing can be refused yet.
func refusedAnswerer(t *testing.T, before ...func(*Endpoint)) (context.Context, *Endpoint, PromptEvent) {
	t.Helper()
	f := newFixture(t, "b")
	perms := *admin.Permissions(taddr("a"))
	perms.Pub.Deny = append(perms.Pub.Deny, "_INBOX."+f.e.Owner+"."+tkey("b")+".>")
	creds, user := f.e.MintRaw(t, "a", perms)
	if _, err := f.adm.Provision(context.Background(), taddr("a"), user, f.e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	f.creds["a"] = creds
	a := f.client(t, "a")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if err := a.LoadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	for _, set := range before {
		set(a)
	}
	got := make(chan PromptEvent, 1)
	a.TakePrompts(func(p PromptEvent) { got <- p })
	if err := a.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
		t.Fatal(err)
	}
	askedOnce(t, f.client(t, "b"), "ping")
	return ctx, a, <-got
}

// The server refuses what a publishes to the asker: the flush succeeds, and nil would be untrue.
func TestPromptAnswerThatTheServerRefuses(t *testing.T) {
	ctx, a, p := refusedAnswerer(t)
	err := a.AnswerPrompt(ctx, p.RequestID, "pong")
	if !errors.Is(err, nats.ErrPermissionViolation) || !strings.Contains(err.Error(), "does not have the answer") {
		t.Fatalf("got %v", err)
	}
	if !isDone(p) || a.refusals.pending() != 0 {
		t.Errorf("done %v, %d waiters", isDone(p), a.refusals.pending())
	}
}

// stuckHandler has a's error handler wait on the first refusal until the test ends.
func stuckHandler(t *testing.T) func(*Endpoint) {
	return func(a *Endpoint) {
		free := make(chan struct{})
		t.Cleanup(func() { close(free) }) // before a.Close
		parse := a.refusals.parse
		a.refusals.parse = func(err error) (string, bool) { <-free; return parse(err) }
	}
}

// The connection is made anew after the last flush, which clears the client's last error, and the error handler has not
// passed the refusal on: only the new connection shows that nil would be untrue.
func TestPromptAnswerRefusedBeforeAReconnect(t *testing.T) {
	ctx, a, p := refusedAnswerer(t, stuckHandler(t))
	hook := func() { anew(t, a.nc, a.nc.Stats().Reconnects) }
	answerFlushedFn.Store(&hook)
	t.Cleanup(func() { answerFlushedFn.Store(nil) })
	if err := a.AnswerPrompt(ctx, p.RequestID, "pong"); !errors.Is(err, nats.ErrDisconnected) {
		t.Fatalf("got %v", err)
	}
}

// The error handler is stuck on the refusal, so the sentinel does not come back and a quiet connection shows nothing.
func TestPromptAnswerRefusedWhileTheErrorHandlerIsStuck(t *testing.T) {
	ctx, a, p := refusedAnswerer(t, stuckHandler(t), func(a *Endpoint) {
		a.refusals.sentinelWait = 100 * time.Millisecond
	})
	if err := a.AnswerPrompt(ctx, p.RequestID, "pong"); !errors.Is(err, ErrAnswerUnknown) {
		t.Fatalf("got %v", err)
	}
	if a.refusals.pending() != 0 {
		t.Errorf("%d waiters", a.refusals.pending())
	}
}

// An old error on the connection that is not about the answer: the sentinel comes, and the answer is confirmed.
func TestPromptAnswerAfterAnOldError(t *testing.T) {
	a, b, prompts := taking(t)
	res := askedOnce(t, b, "ping")
	p := <-prompts
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	free := make(chan struct{})
	t.Cleanup(func() { close(free) })
	inbox := a.nc.NewInbox()
	sub, err := a.nc.Subscribe(inbox, func(*nats.Msg) { <-free })
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.SetPendingLimits(1, 1024); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if err := a.nc.Publish(inbox, nil); err != nil {
			t.Fatal(err)
		}
	}
	pollFor(t, "the old error", func() bool { return errors.Is(a.nc.LastError(), nats.ErrSlowConsumer) })
	if err := a.AnswerPrompt(ctx, p.RequestID, "pong"); err != nil {
		t.Fatal(err)
	}
	// The sentinel's refusal shows that it was asked.
	if last := a.nc.LastError(); !errors.Is(last, nats.ErrPermissionViolation) {
		t.Errorf("last error: %v", last)
	}
	if r := <-res; r.err != nil || r.out != "pong" {
		t.Errorf("asker: %q %v", r.out, r.err)
	}
}

// Only an error that may stand for a refusal of the answer asks for a settle.
func TestMayBeRefused(t *testing.T) {
	violation := func() error { return fmt.Errorf("%w: publish", nats.ErrPermissionViolation) }
	old := violation()
	for _, c := range []struct {
		name         string
		before, last error
		want         bool
	}{
		{"no error", nil, nil, false},
		{"the same violation as before", old, old, false},
		{"a first violation", nil, old, true},
		{"a new violation with the same text", old, violation(), true},
		{"a shared error before and after", nats.ErrSlowConsumer, nats.ErrSlowConsumer, true},
	} {
		if got := mayBeRefused(c.before, c.last); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// A normal answer makes the server refuse nothing, and nothing about a violation is put in the log.
func TestPromptAnswerCausesNoViolation(t *testing.T) {
	f := newFixture(t, "a", "b")
	lines := make(lineChan, 64)
	a := f.leanClient(t, "a", ClientOptions{PlainLog: log.New(lines, "", 0)})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := a.LoadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	got := make(chan PromptEvent, 1)
	a.TakePrompts(func(p PromptEvent) { got <- p })
	if err := a.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
		t.Fatal(err)
	}
	askedOnce(t, f.client(t, "b"), "ping")
	p := <-got
	before := a.nc.LastError()
	if err := a.AnswerPrompt(ctx, p.RequestID, "pong"); err != nil {
		t.Fatal(err)
	}
	// The client keeps the last error the server sent, so a violation would show here.
	if last := a.nc.LastError(); last != before {
		t.Errorf("the server said %v", last)
	}
	for len(lines) > 0 {
		if line := <-lines; strings.Contains(strings.ToLower(line), "violation") {
			t.Errorf("logged %q", line)
		}
	}
}

// shrinking is a proxy that, once small is set, tells the client a max_payload of 4096.
func shrinking(t *testing.T, url string, small *atomic.Bool) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
			if err != nil {
				_ = c.Close()
				continue
			}
			go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
			go func() {
				defer func() { _ = c.Close(); _ = s.Close() }()
				r := bufio.NewReader(s)
				for { // line by line: the server may say INFO again after the handshake
					line, err := r.ReadString('\n')
					if small.Load() && strings.HasPrefix(line, "INFO ") {
						line = strings.Replace(line, `"max_payload":1048576`, `"max_payload":4096`, 1)
					}
					if _, werr := io.WriteString(c, line); err != nil || werr != nil {
						return
					}
				}
			}()
		}
	}()
	return "nats://" + l.Addr().String()
}

// The limit becomes smaller between the size check and the publish: the same error, and the prompt stays open.
func TestPromptAnswerOverALimitThatShrank(t *testing.T) {
	f := newFixture(t, "a", "b")
	var small atomic.Bool
	cfg := f.cfg("a")
	cfg.URL = shrinking(t, cfg.URL, &small)
	a, err := OpenClient(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := a.LoadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	got := make(chan PromptEvent, 1)
	a.TakePrompts(func(p PromptEvent) { got <- p })
	if err := a.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
		t.Fatal(err)
	}
	res := askedOnce(t, f.client(t, "b"), "ping")
	p := <-got
	hook := func() {
		small.Store(true)
		if err := a.nc.ForceReconnect(); err != nil {
			t.Error(err)
		}
		for (a.nc.MaxPayload() != 4096 || !a.nc.IsConnected()) && ctx.Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	answerCheckedFn.Store(&hook)
	t.Cleanup(func() { answerCheckedFn.Store(nil) })
	var large *AnswerTooLargeError
	err = a.AnswerPrompt(ctx, p.RequestID, strings.Repeat("x", 8192))
	if !errors.As(err, &large) || large.Limit != 4096 || large.Size <= large.Limit || isDone(p) {
		t.Fatalf("got %v, done %v", err, isDone(p))
	}
	answerCheckedFn.Store(nil)
	if err := a.AnswerPrompt(ctx, p.RequestID, "short"); err != nil {
		t.Fatal(err)
	}
	if r := <-res; r.err != nil || r.out != "short" {
		t.Errorf("asker: %q %v", r.out, r.err)
	}
}
