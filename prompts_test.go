package mash

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/testenv"
)

type asking struct {
	answer string
	err    error
}

// askLater is an Ask of alice by e, under way.
func askLater(t *testing.T, e *Endpoint, text string) <-chan asking {
	t.Helper()
	ctx := within(t, 30*time.Second)
	out := make(chan asking, 1)
	go func() {
		a, err := e.Ask(ctx, alice, text)
		out <- asking{a, err}
	}()
	return out
}

func end[T any](t *testing.T, out <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-out:
	case <-time.After(20 * time.Second):
		t.Fatal("did not end")
	}
	return v
}

func answered(t *testing.T, out <-chan asking, want string) {
	t.Helper()
	if r := end(t, out); r.err != nil || r.answer != want {
		t.Errorf("Ask: %q %v, want %q", r.answer, r.err, want)
	}
}

func refused(t *testing.T, out <-chan asking, says string) {
	t.Helper()
	if r := end(t, out); r.err == nil || !strings.Contains(r.err.Error(), says) {
		t.Errorf("Ask: %q %v, want %q", r.answer, r.err, says)
	}
}

// takes is a held endpoint of alice that takes prompts, and another of hers to ask it.
func takes(t *testing.T) (d *deployment, e, other *Endpoint) {
	t.Helper()
	d, a, _, other := holdPair(t)
	e = openOK(t, a)
	holdOK(t, e)
	switchOn(t, e)
	return d, e, other
}

// switchOn is a first NextPrompt, which finds nothing.
func switchOn(t *testing.T, e *Endpoint) {
	t.Helper()
	if p, err := e.NextPrompt(within(t, 300*time.Millisecond)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NextPrompt: %+v %v", p, err)
	}
}

func waits(t *testing.T, e *Endpoint, n int) {
	t.Helper()
	eventually(t, "queued", func() bool {
		e.prompts.mu.Lock()
		defer e.prompts.mu.Unlock()
		return len(e.prompts.waiting) == n
	})
}

type next struct {
	p   *Prompt
	err error
}

func nextLater(e *Endpoint, ctx context.Context) <-chan next {
	out := make(chan next, 1)
	go func() {
		p, err := e.NextPrompt(ctx)
		out <- next{p, err}
	}()
	time.Sleep(200 * time.Millisecond) // for it to wait
	return out
}

func nextOK(t *testing.T, e *Endpoint) *Prompt {
	t.Helper()
	p, err := e.NextPrompt(within(t, 10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func answerOK(t *testing.T, p *Prompt, text string) {
	t.Helper()
	if err := p.Answer(context.Background(), text); err != nil {
		t.Fatal(err)
	}
}

func answerFails(t *testing.T, p *Prompt, ctx context.Context, text string, want error, says ...string) {
	t.Helper()
	err := p.Answer(ctx, text)
	if err == nil {
		t.Fatal("answered")
	}
	if want != nil && !errors.Is(err, want) {
		t.Errorf("got %v, want %v", err, want)
	}
	for _, s := range says {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("%q does not say %q", err, s)
		}
	}
	saidNothingInternal(t, err)
}

func TestPromptAskGetsTheAnswer(t *testing.T) {
	_, e, other := takes(t)
	got := nextLater(e, within(t, 10*time.Second))
	res := askLater(t, other, "ping")
	r := end(t, got)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.p.From != peer || r.p.Trust != TrustVerified || r.p.Text != "ping" {
		t.Errorf("prompt %+v", r.p)
	}
	answerOK(t, r.p, "pong")
	answered(t, res, "pong")
	answerFails(t, r.p, context.Background(), "again", nil, "answered already")
}

func TestPromptRefusedBeforeTheFirstNextPrompt(t *testing.T) {
	_, a, _, other := holdPair(t)
	e := openOK(t, a)
	holdOK(t, e)
	refused(t, askLater(t, other, "early"), "this program takes no prompts")
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := e.NextPrompt(ended)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "had ended before") {
		t.Errorf("an ended context: %v", err)
	}
	refused(t, askLater(t, other, "still early"), "this program takes no prompts")
	switchOn(t, e)
	res := askLater(t, other, "now")
	answerOK(t, nextOK(t, e), "yes")
	answered(t, res, "yes")
}

func TestPromptNextWithoutTheName(t *testing.T) {
	_, a, _, _ := holdPair(t)
	e := openOK(t, a)
	_, err := e.NextPrompt(within(t, time.Second))
	wantKind(t, err, ErrNotHeld)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.NextPrompt(within(t, time.Second)); !errors.Is(err, errClosed) {
		t.Errorf("closed: %v", err)
	}
}

func TestPromptNeitherFromNextPrompt(t *testing.T) {
	for _, p := range []*Prompt{nil, {}, {Text: "made by hand"}} {
		answerFails(t, p, context.Background(), "x", nil, "NextPrompt returned")
	}
}

func TestPromptsWaitInOrder(t *testing.T) {
	_, e, other := takes(t)
	var res []<-chan asking
	for i, text := range []string{"one", "two", "three"} {
		res = append(res, askLater(t, other, text))
		waits(t, e, i+1)
	}
	for i, text := range []string{"one", "two", "three"} {
		p := nextOK(t, e)
		if p.Text != text {
			t.Errorf("got %q, want %q", p.Text, text)
		}
		answerOK(t, p, p.Text+" done")
		answered(t, res[i], text+" done")
	}
}

func TestPromptEachToOneNextPrompt(t *testing.T) {
	_, e, other := takes(t)
	texts := []string{"a", "b", "c", "d", "e"}
	got := make(chan next, len(texts))
	for range texts {
		out := nextLater(e, within(t, 20*time.Second))
		go func() { got <- <-out }()
	}
	var res []<-chan asking
	for _, text := range texts {
		res = append(res, askLater(t, other, text))
	}
	var had []string
	for range texts {
		r := end(t, got)
		if r.err != nil {
			t.Fatal(r.err)
		}
		had = append(had, r.p.Text)
		answerOK(t, r.p, r.p.Text)
	}
	slices.Sort(had)
	if !slices.Equal(had, texts) {
		t.Errorf("had %q", had)
	}
	for i, text := range texts {
		answered(t, res[i], text)
	}
}

// arrive puts prompts into the queue at once, with one wake, and runs then before anything can look at the queue.
func arrive(e *Endpoint, then func(), texts ...string) {
	e.prompts.mu.Lock()
	defer e.prompts.mu.Unlock()
	for _, text := range texts {
		e.prompts.waiting = append(e.prompts.waiting,
			endpoint.PromptEvent{RequestID: text, Text: text, Done: make(chan struct{})})
	}
	e.prompts.signal()
	then()
}

func TestPromptOneWakeForTwo(t *testing.T) {
	_, e, _ := takes(t)
	first := nextLater(e, within(t, 10*time.Second))
	second := nextLater(e, within(t, 10*time.Second))
	arrive(e, func() {}, "one", "two")
	for _, out := range []<-chan next{first, second} {
		if r := end(t, out); r.err != nil {
			t.Error(r.err)
		}
	}
}

// The context of the call that gets the wake ends before it can take: the other call gets the prompt. It ends at once, or
// after a pause in which the woken call has looked at the context and waits for the lock. Which call gets the wake is the
// runtime's choice, so each of the two is the one that ends once.
func TestPromptArrivesAsAContextEnds(t *testing.T) {
	for _, pause := range []time.Duration{0, 100 * time.Millisecond} {
		for i, name := range []string{"the first ends", "the second ends"} {
			t.Run(fmt.Sprintf("%s after %v", name, pause), func(t *testing.T) {
				_, e, _ := takes(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctxs := []context.Context{within(t, 10*time.Second), within(t, 10*time.Second)}
				ctxs[i] = ctx
				out := []<-chan next{nextLater(e, ctxs[0]), nextLater(e, ctxs[1])}
				arrive(e, func() { time.Sleep(pause); cancel() }, "one")
				if r := end(t, out[i]); !errors.Is(r.err, context.Canceled) {
					t.Errorf("the one that ends: %+v %v", r.p, r.err)
				}
				if r := end(t, out[1-i]); r.err != nil || r.p.Text != "one" {
					t.Errorf("the other: %+v %v", r.p, r.err)
				}
			})
		}
	}
}

func TestPromptNextEnds(t *testing.T) {
	_, e, _ := takes(t)
	ctx, cancel := context.WithCancel(context.Background())
	out := nextLater(e, ctx)
	cancel()
	if r := end(t, out); !errors.Is(r.err, context.Canceled) || !strings.Contains(r.err.Error(), "waited for a prompt") {
		t.Errorf("a cancel: %v", r.err)
	}
	out = nextLater(e, context.Background())
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if r := end(t, out); !errors.Is(r.err, errClosed) {
		t.Errorf("at Close: %v", r.err)
	}
}

// A lost name ends the wait and refuses what waits; a prompt taken before can still be answered.
func TestPromptNameLost(t *testing.T) {
	shortWatch(t)
	d, e, other := takes(t)
	first := askLater(t, other, "taken")
	p := nextOK(t, e)
	second := askLater(t, other, "queued")
	waits(t, e, 1)
	d.takeOver(t)
	refused(t, second, "ended before it took the prompt")
	_, err := e.NextPrompt(within(t, 10*time.Second))
	wantKind(t, err, ErrNameHeld)
	saidNothingInternal(t, err)
	answerOK(t, p, "late")
	answered(t, first, "late")
}

func TestPromptNextEndsOnALostName(t *testing.T) {
	shortWatch(t)
	d, e, _ := takes(t)
	out := nextLater(e, context.Background())
	d.takeOver(t)
	r := end(t, out)
	wantKind(t, r.err, ErrNameHeld)
	saidNothingInternal(t, r.err)
}

func TestPromptQueuedRefusedAtClose(t *testing.T) {
	_, e, other := takes(t)
	res := askLater(t, other, "queued")
	waits(t, e, 1)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	refused(t, res, "ended before it took the prompt")
}

func TestPromptArrivesAfterTheEnd(t *testing.T) {
	_, e, other := takes(t)
	e.prompts.end()
	refused(t, askLater(t, other, "too late"), "ended before it took the prompt")
}

func TestPromptTimedOutIsSkipped(t *testing.T) {
	old := endpoint.PromptTimeout
	endpoint.PromptTimeout = 2 * time.Second
	t.Cleanup(func() { endpoint.PromptTimeout = old })
	_, e, other := takes(t)
	refused(t, askLater(t, other, "old"), "no reply")
	if p, err := e.NextPrompt(within(t, 300*time.Millisecond)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a timed out prompt: %+v %v", p, err)
	}
	refused(t, askLater(t, other, "older"), "no reply")
	res := askLater(t, other, "new")
	// The one that is over left when this one came.
	eventually(t, "the new one alone", func() bool {
		e.prompts.mu.Lock()
		defer e.prompts.mu.Unlock()
		w := e.prompts.waiting
		return len(w) > 0 && w[len(w)-1].Text == "new"
	})
	waits(t, e, 1)
	p := nextOK(t, e)
	if p.Text != "new" {
		t.Errorf("got %q", p.Text)
	}
	answerOK(t, p, "ok")
	answered(t, res, "ok")
}

func TestPromptAnswerTooLarge(t *testing.T) {
	_, e, other := takes(t)
	res := askLater(t, other, "ping")
	p := nextOK(t, e)
	answerFails(t, p, context.Background(), strings.Repeat("x", 2<<20), ErrTooLarge, "send a shorter one")
	answerOK(t, p, "short")
	answered(t, res, "short")
}

func TestPromptAnswerNotUTF8(t *testing.T) {
	_, e, other := takes(t)
	res := askLater(t, other, "ping")
	p := nextOK(t, e)
	answerFails(t, p, context.Background(), "a\xffb", nil, "not valid UTF-8", "nothing was sent")
	answerOK(t, p, "pong")
	answered(t, res, "pong")
}

func TestPromptAnswerThatTheServerRefuses(t *testing.T) {
	d := start(t, testenv.Options{})
	b, _ := d.add(t, peer)
	a := address(t, alice)
	asker := address(t, peer)
	perms := *admin.Permissions(a)
	perms.Pub.Deny = append(perms.Pub.Deny, "_INBOX."+asker.Owner+"."+asker.Flat()+".>")
	creds, user := d.env.MintRaw(t, a.Flat(), perms)
	if _, err := d.adm[a.Owner].Provision(context.Background(), a, user, d.env.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	other := openOK(t, b)
	e := openOK(t, d.options(alice, creds))
	holdOK(t, e)
	switchOn(t, e)
	// Not Ask: its look for the endpoint is answered to the asker too, which the server refuses here.
	s, err := a.Subjects()
	if err != nil {
		t.Fatal(err)
	}
	asking := within(t, 8*time.Second)
	go func() { _ = other.ep.Prompt(asking, s.Prompt, "ping", io.Discard) }()
	p := nextOK(t, e)
	answerFails(t, p, context.Background(), "pong", ErrNotAllowed, "publish to the asker", "does not have the answer")
}

func TestPromptAnswerWithAnEndedContext(t *testing.T) {
	_, e, other := takes(t)
	res := askLater(t, other, "ping")
	p := nextOK(t, e)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	answerFails(t, p, ended, "x", context.Canceled, "nothing was sent", "can be called again")
	answerOK(t, p, "pong")
	answered(t, res, "pong")
}

func TestPromptAnswerOverACutLine(t *testing.T) {
	d, a, _, other := holdPair(t)
	l := newLine(t, d.env.URL)
	a.Servers = []string{l.url}
	e := openOK(t, a)
	holdOK(t, e)
	switchOn(t, e)
	askLater(t, other, "ping")
	p := nextOK(t, e)
	l.cut()
	ctx := within(t, 2*time.Second)
	err := p.Answer(ctx, "pong")
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrUnreachable) {
		t.Errorf("over a cut line: %v", err)
	}
	// Nothing was sent when the client had seen the cut before Answer published.
	if err == nil || !strings.Contains(err.Error(), mayHave) && !strings.Contains(err.Error(), "nothing was sent") {
		t.Errorf("%v does not say %q", err, mayHave)
	}
	saidNothingInternal(t, err)
}

func TestPromptAnswerWhileTheConnectionIsDown(t *testing.T) {
	d, a, _, other := holdPair(t)
	l := newLine(t, d.env.URL)
	a.Servers = []string{l.url}
	e := openOK(t, a)
	holdOK(t, e)
	switchOn(t, e)
	res := askLater(t, other, "ping")
	p := nextOK(t, e)
	l.cut()
	eventually(t, "down", e.ep.Down)
	answerFails(t, p, context.Background(), "pong", ErrUnreachable, "nothing was sent and Answer can be called again",
		"the connection is down: ")
	l.heal()
	eventually(t, "up again", func() bool { return !e.ep.Down() })
	answerOK(t, p, "the whole answer")
	answered(t, res, "the whole answer")
}

func TestPromptAnswerAgainWhileTheConnectionIsDown(t *testing.T) {
	d, a, _, other := holdPair(t)
	l := newLine(t, d.env.URL)
	a.Servers = []string{l.url}
	e := openOK(t, a)
	holdOK(t, e)
	switchOn(t, e)
	res := askLater(t, other, "ping")
	p := nextOK(t, e)
	answerOK(t, p, "pong")
	answered(t, res, "pong")
	l.cut()
	eventually(t, "down", e.ep.Down)
	err := p.Answer(context.Background(), "again")
	var gone *endpoint.NoOpenPromptError
	if !errors.As(err, &gone) || gone.RequestID != p.id || errors.Is(err, ErrUnreachable) ||
		!strings.Contains(err.Error(), "answered already") || strings.Contains(err.Error(), "nothing was sent") {
		t.Errorf("Answer: %v", err)
	}
}

func TestPromptCloseRefusesWhatWasTaken(t *testing.T) {
	_, e, other := takes(t)
	done := askLater(t, other, "done")
	answerOK(t, nextOK(t, e), "yes")
	res := askLater(t, other, "taken")
	p := nextOK(t, e)
	answered(t, done, "yes")
	if n := len(e.prompts.unansweredTaken()); n != 1 {
		t.Errorf("%d taken and not answered", n)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	refused(t, res, "ended before it answered the prompt") // end waits less than the Ask and the prompt last
	answerFails(t, p, context.Background(), "late", errClosed)
}

// heldDeadline is a context that runs hold the first time its deadline is asked for, which Answer does before it
// publishes anything.
type heldDeadline struct {
	context.Context
	once *sync.Once
	hold func()
}

func (c heldDeadline) Deadline() (time.Time, bool) {
	c.once.Do(c.hold)
	return c.Context.Deadline()
}

// Close comes while Answer is under way and has not sent: the asker is refused and Answer says closed.
func TestPromptCloseWhileAnswerIsUnderWay(t *testing.T) {
	_, e, other := takes(t)
	res := askLater(t, other, "ping")
	p := nextOK(t, e)
	held, goOn := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(goOn) })
	defer release()
	ctx := heldDeadline{within(t, 20*time.Second), new(sync.Once), func() { close(held); <-goOn }}
	out := make(chan error, 1)
	go func() { out <- p.Answer(ctx, "late") }()
	end(t, held)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	refused(t, res, "ended before it answered the prompt")
	release()
	if err := end(t, out); !errors.Is(err, errClosed) || strings.Contains(err.Error(), mayHave) {
		t.Errorf("Answer: %v", err)
	}
}

// The connection is down and the client holds its lock: Answer says at once that nothing was sent.
func TestPromptAnswerWhileTheClientConnects(t *testing.T) {
	d, a, _, other := holdPair(t)
	g := newCutter(t, d.env.URL)
	a.Servers = g.urls
	a.openTimeout = 5 * time.Second // the client's connect timeout
	e := openOK(t, a)
	holdOK(t, e)
	switchOn(t, e)
	askLater(t, other, "ping")
	p := nextOK(t, e)
	t.Cleanup(func() { g.set(gateRefuses) }) // before Close, which waits for that lock
	mark := "HPUB"
	g.mark.Store(&mark)
	_, _ = e.Send(within(t, 200*time.Millisecond), peer, "cut here", SendOptions{})
	eventually(t, "down", e.ep.Down)
	began := time.Now()
	answerFails(t, p, context.Background(), "pong", ErrUnreachable, "nothing was sent and Answer can be called again",
		"the connection is down: ")
	quickly(t, began)
	g.set(gateRefuses)
	noneAbandoned(t)
}

// The context ends before anything is published: while the call has not begun, and while Answer waits beside it. A
// second Answer then succeeds, and the asker gets that one.
func TestPromptAnswerWhoseContextEndsBeforeThePublish(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("held %v", held), func(t *testing.T) {
			_, e, other := takes(t)
			res := askLater(t, other, "ping")
			p := nextOK(t, e)
			ctx, cancel := context.WithCancel(context.Background())
			goOn, through := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(goOn) })
			defer release()
			e.beforeAnswer = func() {
				cancel()
				if held {
					<-goOn
				}
			}
			e.afterAnswer = func() { close(through) }
			err := p.Answer(ctx, "first")
			if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), mayHave) ||
				!strings.Contains(err.Error(), "nothing was sent and Answer can be called again") {
				t.Errorf("Answer: %v", err)
			}
			release()
			end(t, through)
			e.beforeAnswer, e.afterAnswer = nil, nil
			answerOK(t, p, "second")
			answered(t, res, "second")
		})
	}
}

// The answer was published before Answer gave up: it does not say that nothing was sent.
func TestPromptAnswerGivenUpAfterThePublish(t *testing.T) {
	_, e, other := takes(t)
	res := askLater(t, other, "ping")
	p := nextOK(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	goOn := make(chan struct{})
	release := sync.OnceFunc(func() { close(goOn) })
	defer release()
	e.afterAnswer = func() { cancel(); <-goOn }
	err := p.Answer(ctx, "pong")
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), mayHave) ||
		strings.Contains(err.Error(), "nothing was sent") {
		t.Errorf("Answer: %v", err)
	}
	answered(t, res, "pong")
}

// Close comes during an Answer that has published nothing: closed, and nothing about what the asker may have.
func TestPromptCloseDuringAnUnsentAnswer(t *testing.T) {
	_, e, other := takes(t)
	res := askLater(t, other, "ping")
	p := nextOK(t, e)
	held, goOn := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(goOn) })
	defer release()
	e.beforeAnswer = func() { close(held); <-goOn }
	out := make(chan error, 1)
	ctx := within(t, 20*time.Second)
	go func() { out <- p.Answer(ctx, "late") }()
	end(t, held)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if err := end(t, out); !errors.Is(err, errClosed) || strings.Contains(err.Error(), mayHave) {
		t.Errorf("Answer: %v", err)
	}
	refused(t, res, "ended before it answered the prompt")
}

// The server does not get the answer, and the connection stays up: no nil.
func TestPromptAnswerThatStaysOnTheWay(t *testing.T) {
	d, a, _, other := holdPair(t)
	url, mute := muter(t, d.env.URL)
	a.Servers = []string{url}
	e := openOK(t, a)
	holdOK(t, e)
	switchOn(t, e)
	askLater(t, other, "ping")
	p := nextOK(t, e)
	mute("pong")
	answerFails(t, p, within(t, 2*time.Second), "pong", context.DeadlineExceeded, mayHave)
}

func TestPromptAnswerAfterClose(t *testing.T) {
	_, e, other := takes(t)
	askLater(t, other, "ping")
	p := nextOK(t, e)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	answerFails(t, p, context.Background(), "x", errClosed)
}
