package endpoint

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/sap"
)

// asked sends a prompt from b to a and returns what comes of it.
func asked(t *testing.T, b *Endpoint, text string) <-chan struct {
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
	if r := <-asked(t, b, "early"); !errors.As(r.err, &refused) || refused.Code != "503" {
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
	res := asked(t, b, "ping")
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
	res := asked(t, b, "ping")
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
	res := asked(t, b, "ping")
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
	asked(t, b, "ping")
	p := <-prompts
	a.nc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.AnswerPrompt(ctx, p.RequestID, "pong"); !errors.Is(err, nats.ErrConnectionClosed) {
		t.Fatalf("got %v", err)
	}
	if isDone(p) {
		t.Error("the prompt ended though nothing was sent")
	}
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
				for {
					n, err := c.Read(buf)
					if bytes.Contains(buf[:n], []byte(mark)) && dropped.CompareAndSwap(false, true) {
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
	asked(t, f.client(t, "b"), "ping")
	p := <-got
	was := a.nc.Stats().Reconnects
	hook := func() {
		for a.nc.Stats().Reconnects == was && ctx.Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	answerSentHook.Store(&hook)
	t.Cleanup(func() { answerSentHook.Store(nil) })
	if err := a.AnswerPrompt(ctx, p.RequestID, "the-lost-answer"); !errors.Is(err, nats.ErrDisconnected) {
		t.Fatalf("got %v", err)
	}
}
