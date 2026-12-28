package mash

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/testenv"
)

// limitEnded is that err is that of a call that mash's own time limit ended and that may be made again.
func limitEnded(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrUnreachable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%s: %v, want ErrUnreachable and DeadlineExceeded", what, err)
	}
}

// The server does not get what a call with no deadline sends, and the connection stays up.
func TestLimitEndsAReceivingCall(t *testing.T) {
	for _, name := range []string{"Confirm", "Fetch"} {
		t.Run(name, func(t *testing.T) {
			d, a, _, other := holdPair(t)
			url, mute := muter(t, d.env.URL)
			a.Servers = []string{url}
			a.callTimeout = 2 * time.Second
			e := openOK(t, a)
			holdOK(t, e)
			sendOK(t, other, alice, "one", SendOptions{})
			m := receiveOK(t, e)
			mute("PUB ")
			var err error
			if name == "Confirm" {
				err = e.Confirm(context.Background(), m)
			} else {
				_, err = e.Fetch(context.Background(), 1)
			}
			if e.ep.Down() {
				t.Fatal("the connection is down")
			}
			limitEnded(t, name, err)
		})
	}
}

// A Hold or a Who that waits for another one until mash's own time limit.
func TestLimitEndsAWaitForAnotherCall(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	a.callTimeout = 200 * time.Millisecond
	e := openOK(t, a)

	e.holdTurn <- struct{}{}
	err := e.Hold(context.Background())
	limitEnded(t, "Hold", err)
	if err := e.Hold(within(t, 200*time.Millisecond)); errors.Is(err, ErrUnreachable) {
		t.Errorf("Hold with a deadline: %v", err)
	}
	<-e.holdTurn

	e.whoTurn <- struct{}{}
	_, err = e.Who(context.Background())
	limitEnded(t, "Who", err)
	if _, err := e.Who(within(t, 200*time.Millisecond)); errors.Is(err, ErrUnreachable) {
		t.Errorf("Who with a deadline: %v", err)
	}
	<-e.whoTurn
}

// mash's own time limit ends an Answer that has published nothing.
func TestLimitEndsAnUnsentAnswer(t *testing.T) {
	_, a, _, other := holdPair(t)
	a.callTimeout = 2 * time.Second
	e := openOK(t, a)
	holdOK(t, e)
	switchOn(t, e)
	res := askLater(t, other, "ping")
	p := nextOK(t, e)
	goOn, through := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(goOn) })
	defer release()
	e.beforeAnswer = func() { <-goOn }
	e.afterAnswer = func() { close(through) }
	err := p.Answer(context.Background(), "first")
	limitEnded(t, "Answer", err)
	if err == nil || !strings.Contains(err.Error(), "nothing was sent") {
		t.Errorf("Answer: %v", err)
	}
	release()
	end(t, through)
	e.beforeAnswer, e.afterAnswer = nil, nil
	answerOK(t, p, "second")
	answered(t, res, "second")
}

// cutAndWait cuts the line and waits until e has heard of it. It may run beside the test's goroutine.
func cutAndWait(t *testing.T, l *line, e *Endpoint) {
	l.cut()
	for stop := time.Now().Add(30 * time.Second); !e.ep.Down(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(stop) {
			t.Error("never down")
			return
		}
	}
}

// The connection is lost and then the call's time ends, mash's own or the caller's. After the publish the answer may
// have arrived, so the error is not ErrUnreachable either way; before it, only mash's own limit makes it that.
func TestLimitAndCallerAtAnAnswerWhileDown(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sent, caller bool
	}{
		{"sent, own limit", true, false},
		{"sent, caller", true, true},
		{"unsent, caller", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, a, _, other := holdPair(t)
			l := newLine(t, d.env.URL)
			a.Servers = []string{l.url}
			if !tc.caller {
				a.callTimeout = 3 * time.Second
			}
			e := openOK(t, a)
			holdOK(t, e)
			switchOn(t, e)
			askLater(t, other, "ping")
			p := nextOK(t, e)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			goOn := make(chan struct{})
			release := sync.OnceFunc(func() { close(goOn) })
			defer release()
			hook := func() {
				cutAndWait(t, l, e)
				if tc.caller {
					cancel()
				}
				if tc.sent {
					<-goOn // until Answer has given up
				}
			}
			if tc.sent {
				e.afterAnswer = hook
			} else {
				e.beforeAnswer = hook
			}
			err := p.Answer(ctx, "pong")
			want, says := context.DeadlineExceeded, mayHave
			if tc.caller {
				want = context.Canceled
			}
			if !tc.sent {
				says = "nothing was sent"
			}
			if !errors.Is(err, want) || errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), says) ||
				!strings.Contains(err.Error(), "the connection is down") {
				t.Errorf("Answer: %v", err)
			}
		})
	}
}

// The caller's own context ends while the connection is down: the text says down, and the error is not ErrUnreachable.
func TestCallerEndsAWaitWhileDown(t *testing.T) {
	d, a, _, other := holdPair(t)
	l := newLine(t, d.env.URL)
	a.Servers = []string{l.url}
	e := openOK(t, a)
	holdOK(t, e)
	switchOn(t, e)
	sendOK(t, other, alice, "one", SendOptions{})
	m := receiveOK(t, e)
	cutAndWait(t, l, e)
	for name, call := range map[string]func(context.Context) error{
		"Receive":    func(ctx context.Context) error { _, err := e.Receive(ctx); return err },
		"Confirm":    func(ctx context.Context) error { return e.Confirm(ctx, m) },
		"NextPrompt": func(ctx context.Context) error { _, err := e.NextPrompt(ctx); return err },
	} {
		err := call(within(t, 500*time.Millisecond))
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnreachable) ||
			!strings.Contains(err.Error(), "the connection is down") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
