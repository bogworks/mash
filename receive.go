package mash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sap"
)

// tookHook runs after the core has handed out mail and before the call has it (tests).
var tookHook func()

func (e *Endpoint) receive(ctx context.Context) (*Mail, error) {
	c, err := e.receiving(ctx, "Receive", 0)
	if err != nil {
		return nil, err
	}
	defer c.done()
	type taken struct {
		m   *endpoint.Received
		err error
	}
	got := handOver(c.act, func() taken {
		m, err := c.r.Next(c.act)
		if m != nil && tookHook != nil {
			tookHook()
		}
		return taken{m, err}
	}, func(t taken) { c.r.PutBack(t.m) })
	if got.m != nil {
		return mailOf(got.m), nil
	}
	return nil, e.receiveError(c.caller, c.ctx, got.err, "Receive waited for mail")
}

func (e *Endpoint) fetch(ctx context.Context, max int) ([]*Mail, error) {
	c, err := e.receiving(ctx, "Fetch", e.callTimeout)
	if err != nil {
		return nil, err
	}
	defer c.done()
	type taken struct {
		m        []*endpoint.Received
		err      error
		returned bool
	}
	got := handOver(c.act, func() taken {
		m, err := c.r.Fetch(c.act, max)
		if len(m) > 0 && tookHook != nil {
			tookHook()
		}
		return taken{m, err, true}
	}, func(t taken) {
		for _, m := range t.m {
			c.r.PutBack(m)
		}
	})
	if !got.returned || got.err != nil {
		return nil, e.receiveError(c.caller, c.ctx, got.err, "Fetch asked for mail")
	}
	var out []*Mail
	for _, m := range got.m {
		out = append(out, mailOf(m))
	}
	return out, nil
}

func (e *Endpoint) confirm(ctx context.Context, m *Mail) error {
	c, err := e.receiving(ctx, "Confirm", e.callTimeout, func(r *endpoint.Receiver) error {
		switch {
		case m == nil:
			return errors.New("mash: the argument m is nil: pass a mail that Receive or Fetch returned")
		case !r.Gave(m.got):
			return errors.New("mash: the argument m is not a mail that Receive or Fetch of this Endpoint returned")
		}
		return nil
	})
	if err != nil {
		return err
	}
	defer c.done()
	err, ok := beside(c.act, func() error { return c.r.Confirm(c.act, m.got) })
	if ok && err == nil {
		return nil
	}
	return e.receiveError(c.caller, c.ctx, err, fmt.Sprintf("Confirm waited for the server to note mail #%d", m.Number))
}

// receivingCall is what Receive, Fetch and Confirm work with: the receiver of the held name; caller, the context as it
// was given; ctx, with the call's time limit; act, which Close ends too. The caller calls done.
type receivingCall struct {
	r                *endpoint.Receiver
	caller, ctx, act context.Context
	done             func()
}

// receiving starts such a call. ctx gets limit when it has no deadline (0: none). check looks at the arguments.
func (e *Endpoint) receiving(ctx context.Context, call string, limit time.Duration,
	check ...func(*endpoint.Receiver) error) (c receivingCall, err error) {
	if err := e.holding(); err != nil { // says closed first
		return c, err
	}
	e.holdMu.Lock()
	c.r = e.rcv
	e.holdMu.Unlock()
	for _, f := range check {
		if err := f(c.r); err != nil {
			return c, err
		}
	}
	if err := ctx.Err(); err != nil {
		return c, fmt.Errorf("mash: the context had ended before %s started: %w", call, err)
	}
	c.caller = ctx
	cancelLimit := context.CancelFunc(func() {})
	if _, ok := ctx.Deadline(); !ok && limit > 0 {
		ctx, cancelLimit = context.WithTimeout(ctx, limit)
	}
	act, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.life, cancel)
	c.ctx, c.act, c.done = ctx, act, func() { stop(); cancel(); cancelLimit() }
	return c, nil
}

// handOver runs take beside and returns what it returned, or the zero value when the wait was given up. What take
// returns after that goes to back: it reaches the caller or back, never both and never neither.
func handOver[T any](ctx context.Context, take func() T, back func(T)) (got T) {
	var mu sync.Mutex
	left := false
	beside(ctx, func() struct{} {
		t := take()
		mu.Lock()
		defer mu.Unlock()
		if left {
			back(t)
		} else {
			got = t
		}
		return struct{}{}
	})
	mu.Lock()
	defer mu.Unlock()
	left = true
	return got
}

// receiveError words why Receive, Fetch, Confirm or NextPrompt failed; err is nil when the wait was given up. waited
// says what for. caller is the context as it was given, ctx the one with the call's time limit.
func (e *Endpoint) receiveError(caller, ctx context.Context, err error, waited string) error {
	var lost *endpoint.LeaseLostError
	switch {
	case e.closed.Load():
		return errClosed
	case errors.As(err, &lost), errors.Is(err, endpoint.ErrDeprovisioned):
		return e.lossError(err)
	}
	if end := ctx.Err(); end != nil {
		out := &apiError{text: fmt.Sprintf("mash: the context ended while %s: %s", waited, end), cause: end}
		if e.ep.Down() {
			down := downError(e.ep.Disconnected())
			out.text, out.kind = out.text+"; the connection is down: "+said(down), downKind(caller, down)
		}
		return ownLimit(caller, ctx, out)
	}
	if e.ep.Down() {
		return downError(e.ep.Disconnected())
	}
	if gone := unreadable(err); gone != nil {
		return gone
	}
	var answered *jetstream.APIError
	if errors.As(err, &answered) {
		text := "mash: the server answered with an error while " + waited + ": " + answered.Description
		if passing(err) {
			return &apiError{text: text + "; try again", kind: ErrUnreachable, cause: err}
		}
		return &apiError{text: text, cause: err} // it can last, so a program must not try for ever
	}
	// The core names what it reads from; a caller of this package knows nothing of it.
	return &apiError{text: "mash: the server did not answer while " + waited + "; try again", kind: ErrUnreachable,
		cause: err}
}

// receivingError is why Hold could not start to receive, without the core's names for what it reads from.
func receivingError(err error) error {
	if gone := unreadable(err); gone != nil {
		return gone
	}
	if cause := errors.Unwrap(err); cause != nil {
		return fmt.Errorf("starting to receive mail: %w", cause)
	}
	return err
}

// unreadable words the server's answer that the mailbox is not there; nil for any other error.
func unreadable(err error) error {
	if errors.Is(err, jetstream.ErrConsumerNotFound) || errors.Is(err, jetstream.ErrStreamNotFound) {
		return &apiError{text: "mash: the mailbox cannot be read; ask the administrator", cause: err}
	}
	return nil
}

// mailOf is one mail of the core as a program gets it. The core hands out verified mail only.
func mailOf(r *endpoint.Received) *Mail {
	m := r.Mail
	return &Mail{Number: m.Seq, Key: r.Nonce, From: sap.Display(m.From), Trust: Trust(m.Trust), Time: m.At,
		Kind: cmp.Or(Kind(m.Kind), Task), Urgent: m.Urgent, Text: string(m.Body),
		InReplyTo: m.ReplyTo, Forwarded: originOf(m.Via),
		Signed: Signed{Subject: r.Subject, Header: r.Sender, Body: m.Body, PublicKey: r.PublicKey}, got: r}
}

// originOf reads the core's "<origin> #<seq>"; nil when it is empty or not one.
func originOf(via string) *Origin {
	from, n, ok := strings.Cut(via, " #")
	seq, err := strconv.ParseUint(n, 10, 64)
	if !ok || from == "" || err != nil {
		return nil
	}
	return &Origin{From: sap.Display(from), Number: seq}
}
