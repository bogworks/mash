package endpoint

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// loseError drops the next error that q's answerer publishes and breaks the connection at the PING after it, so that
// what is published between the two still arrives. It returns what waits for the break and the new connection.
func (q *asked) loseError(t *testing.T) (settle func()) {
	t.Helper()
	was := q.a.nc.Stats().Reconnects
	cut := make(chan struct{})
	q.proxy.mu.Lock()
	q.proxy.cut, q.proxy.lose = cut, "HPUB _INBOX."
	q.proxy.mu.Unlock()
	return func() {
		t.Helper()
		pollFor(t, "the error to be dropped", func() bool {
			q.proxy.mu.Lock()
			defer q.proxy.mu.Unlock()
			return q.proxy.lose == ""
		})
		_ = q.a.nc.Flush() // a PING, where the answerer sends none of its own
		select {
		case <-cut:
		case <-time.After(20 * time.Second):
			t.Fatal("the connection did not break")
		}
		back(t, q.a.nc, was)
	}
}

const sentinelChunk = `{"type":"status","data":"sentinel"}`

// ends publishes a sentinel on the reply subject and returns the errors and empty ends that came before it, in order:
// an error as its code and text, an empty end as "end".
func (q *asked) ends(t *testing.T, reply string) []string {
	t.Helper()
	if err := errors.Join(q.a.nc.Publish(reply, []byte(sentinelChunk)), q.a.nc.Flush()); err != nil {
		t.Fatal(err)
	}
	var got []string
	for {
		m, err := q.wire.NextMsg(10 * time.Second)
		if err != nil {
			t.Fatalf("no sentinel on the reply subject: %v", err)
		}
		switch {
		case string(m.Data) == sentinelChunk:
			return got
		case emptyEnd(m):
			got = append(got, "end")
		case m.Header.Get("Nats-Service-Error-Code") != "":
			got = append(got, m.Header.Get("Nats-Service-Error-Code")+" "+m.Header.Get("Nats-Service-Error"))
		}
	}
}

// notAnswered wants no end on the wire and an asker that does not take the prompt for answered.
func (q *asked) notAnswered(t *testing.T) {
	t.Helper()
	q.a.svc().ending.Wait()
	if got := q.ends(t, q.wire.Subject); len(got) != 0 {
		t.Errorf("on the reply subject: %q, want nothing", got)
	}
	q.stop()
	if err := <-q.err; err == nil {
		t.Error("the asker got no error: it takes the prompt for answered")
	}
}

func TestRefusalLostSendsNoEmptyEnd(t *testing.T) {
	q := ask(t)
	settle := q.loseError(t)
	q.a.RefusePrompt(q.id, "not today")
	settle()
	q.notAnswered(t)
}

func TestTimeoutErrorLostSendsNoEmptyEnd(t *testing.T) {
	setVar(t, &PromptTimeout, 5*time.Second)
	q := ask(t)
	q.loseError(t)() // the timeout publishes the 500
	q.notAnswered(t)
}

// The refusal comes from handlePrompt, on the subscription's goroutine.
func TestRefusalInTheHandlerLostSendsNoEmptyEnd(t *testing.T) {
	f := newFixture(t, "a", "b")
	q := &asked{proxy: newCutter(t, f.e.URL), err: make(chan error, 1)}
	cfg := f.cfg("a")
	cfg.URL = q.proxy.url
	ctx := context.Background()
	a, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	q.a = a
	if err := a.LoadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
		t.Fatal(err)
	}
	b := f.client(t, "b")
	inbox := secretInbox(b.nc)
	if q.wire, err = b.nc.SubscribeSync(inbox); err != nil {
		t.Fatal(err)
	}
	m, err := promptMsg(b.sid, b.key, mustSubj(taddr("a")).Prompt, inbox, "hello")
	if err != nil {
		t.Fatal(err)
	}
	pctx, pcancel := context.WithTimeout(ctx, 40*time.Second)
	t.Cleanup(pcancel)
	q.stop = pcancel
	sub, err := b.nc.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	settle := q.loseError(t)
	go func() { q.err <- promptChunks(pctx, b.nc, nil, sub, m, &q.out) }()
	settle()
	a.svc().ending.Wait()
	if got := q.ends(t, inbox); len(got) != 0 {
		t.Errorf("on the reply subject: %q, want nothing", got)
	}
	q.stop()
	if err := <-q.err; err == nil {
		t.Error("the asker got no error: it takes the prompt for answered")
	}
}

func TestRefusalEndsOnceErrorFirst(t *testing.T) {
	q := ask(t)
	q.a.RefusePrompt(q.id, "not today")
	q.a.RefusePrompt(q.id, "again")
	_ = q.a.Reply(q.id, "late", true)
	q.a.svc().ending.Wait()
	want := []string{"503 not today", "end"}
	if got := q.ends(t, q.wire.Subject); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("on the reply subject: %q, want %q", got, want)
	}
	var refused *PromptRefusedError
	if err := <-q.err; !errors.As(err, &refused) || refused.Code != "503" || refused.Desc != "not today" {
		t.Errorf("asker: %v", err)
	}
}

// A service with all the waits it may have starts none: the error goes out alone. A stopped one whose connection is
// open still ends with the empty message.
func TestRefusalAfterStopServiceAndWithoutAWait(t *testing.T) {
	for name, c := range map[string]struct {
		block func(*testing.T, *asked)
		want  []string
	}{
		"stopped": {func(_ *testing.T, q *asked) { q.a.StopService() }, []string{"503 not today", "end"}},
		"full":    {func(t *testing.T, _ *asked) { setVar(t, &maxEndWaits, int32(0)) }, []string{"503 not today"}},
	} {
		t.Run(name, func(t *testing.T) {
			q := ask(t)
			c.block(t, q)
			q.a.RefusePrompt(q.id, "not today")
			q.a.svc().ending.Wait()
			if got := q.ends(t, q.wire.Subject); !slices.Equal(got, c.want) {
				t.Errorf("on the reply subject: %q, want %q", got, c.want)
			}
			var refused *PromptRefusedError
			if err := <-q.err; !errors.As(err, &refused) || refused.Code != "503" {
				t.Errorf("asker: %v", err)
			}
		})
	}
}

// next is the next error or empty end on the reply subject, as ends writes them; "" when none comes within d. It
// needs nothing of q.a, which may be closed.
func (q *asked) next(d time.Duration) string {
	m, err := q.wire.NextMsg(d)
	switch {
	case err != nil:
		return ""
	case emptyEnd(m):
		return "end"
	}
	return m.Header.Get("Nats-Service-Error-Code") + " " + m.Header.Get("Nats-Service-Error")
}

// The wait is slowed, so that Close is there before the server has confirmed the error.
func TestRefusalThenCloseEndsWithTheEmptyMessage(t *testing.T) {
	q := ask(t)
	hook := func() { time.Sleep(300 * time.Millisecond) }
	answerSentHook.Store(&hook)
	t.Cleanup(func() { answerSentHook.Store(nil) })
	q.a.RefusePrompt(q.id, "not today")
	q.a.Close()
	want := []string{"503 not today", "end"}
	if got := []string{q.next(10 * time.Second), q.next(10 * time.Second)}; !slices.Equal(got, want) {
		t.Errorf("on the reply subject: %q, want %q", got, want)
	}
}

// endWaitStacks is how many goroutines of endBeside there are.
func endWaitStacks() int {
	buf := make([]byte, 1<<22)
	n := 0
	for _, s := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(s, "(*Endpoint).endBeside.func") {
			n++
		}
	}
	return n
}

// The release is made short, so that the limit seen is the one of the waits.
func TestCloseWithASilentServerGivesTheWaitsUpAtTheLimit(t *testing.T) {
	setVar(t, &ackTimeout, 2*time.Second)
	setVar(t, &releaseTimeout, 100*time.Millisecond)
	setVar(t, &answerFlushLimit, time.Minute)
	q := ask(t)
	resume := q.proxy.pause()
	t.Cleanup(resume)
	q.a.RefusePrompt(q.id, "not today")
	start := time.Now()
	within(t, 30*time.Second, "Close", q.a.Close)
	if d := time.Since(start); d < ackTimeout || d > ackTimeout+3*time.Second {
		t.Errorf("Close took %v, want about %v", d, ackTimeout)
	}
	pollFor(t, "the wait to end", func() bool { return endWaitStacks() == 0 })
	resume()
	if got := q.next(10 * time.Second); got != "503 not today" {
		t.Errorf("on the reply subject: %q, want the error", got)
	}
	if got := q.next(time.Second); got != "" {
		t.Errorf("after the error: %q, want nothing", got)
	}
}

// Refusals that come beside Close and after it leave no goroutine, and add to no Wait under way.
func TestCloseLeavesNoWait(t *testing.T) {
	q := ask(t)
	s := q.a.svc()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
					q.a.endBeside(s, q.wire.Subject, "503", "not today")
				}
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	within(t, 30*time.Second, "Close", q.a.Close)
	q.a.endBeside(s, q.wire.Subject, "503", "after")
	if n := s.waits.Load(); n != 0 {
		t.Errorf("%d waits after Close", n)
	}
	close(stop)
	wg.Wait()
	pollFor(t, "no goroutine of endBeside", func() bool { return endWaitStacks() == 0 })
}
