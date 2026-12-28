package mash

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/endpoint"
)

// The NATS client can close for good while the program has not called Close: it does not connect again.

const (
	closedForGood = "the connection has closed for good: Close this Endpoint and Open a new one"
	nothingSent   = "; nothing was sent"
)

// serve runs call, a method that needs the server. Once the client has closed for good no further call is run, one that
// waits is ended through its context, and the error says what to do. atStart ends the text of a call that was not run.
func (e *Endpoint) serve(caller context.Context, atStart string, call func(context.Context) error) error {
	gone := e.ep.Gone()
	if e.closed.Load() || gone == nil { // nil: a handle of the door, which is not watched for it
		return call(caller)
	}
	if gone.Err() != nil && caller.Err() == nil {
		return goneError(context.Cause(gone), atStart)
	}
	ctx, cancel := context.WithCancel(caller)
	defer cancel()
	defer context.AfterFunc(gone, cancel)()
	return e.afterGone(caller, call(ctx))
}

// afterGone is err, from a call, as it is returned once the client has closed for good.
func (e *Endpoint) afterGone(caller context.Context, err error) error {
	if err == nil || e.closed.Load() {
		return err
	}
	gone := e.ep.Gone()
	if gone.Err() == nil && e.isClosing(err) {
		// The client ends what waits for it before it runs the callback, which a held log line can delay.
		select {
		case <-gone.Done():
		case <-time.After(ownWords):
		}
	}
	if gone.Err() == nil {
		return err
	}
	why, end := context.Cause(gone), caller.Err()
	var uncertain *UncertainError
	switch {
	case errors.As(err, &uncertain):
		out := *uncertain
		out.gone = closedForGood + " (" + said(why) + ")"
		if end == nil { // else the context's error stays
			out.Err = why
		}
		return &out
	case finalAnswer(err):
		return err
	case end != nil && errors.Is(err, end) && !errors.Is(err, ErrUnreachable) &&
		!strings.Contains(err.Error(), "called again"):
		return err
	}
	// What the call knew of its own effect stays.
	var known string
	for _, s := range []string{nothingSent, "; part of the answer may be missing", mayHaveIt, "; " + mayHave} {
		if strings.Contains(err.Error(), strings.TrimPrefix(s, "; ")) {
			known += s
		}
	}
	if end != nil {
		why = errors.Join(why, end)
	}
	return goneError(why, known)
}

// finalAnswer is whether err is the answer to the call itself, from the server, the directory or the other side: a new
// Endpoint would get the same one.
func finalAnswer(err error) bool {
	for _, kind := range []error{ErrCredentials, ErrNoEndpoint, ErrNotAllowed, ErrTooLarge, ErrNameHeld} {
		if errors.Is(err, kind) {
			return true
		}
	}
	var answered *endpoint.NoOpenPromptError
	var refused *endpoint.PromptRefusedError
	var suspended *endpoint.RecipientSuspendedError
	return errors.As(err, &answered) || errors.As(err, &refused) || errors.As(err, &suspended)
}

// isClosing is whether err can be of a client that has closed, before its callback has said so. It reads only what the
// callbacks stored: a disconnect without a reason is the client closing.
func (e *Endpoint) isClosing(err error) bool {
	down := e.ep.Down()
	return errors.Is(err, nats.ErrConnectionClosed) || !down && errors.Is(err, nats.ErrDisconnected) ||
		down && e.ep.Disconnected() == nil
}

// goneError is the error of a call on an Endpoint whose client closed for good because of why.
func goneError(why error, known string) error {
	var kind error
	if errors.Is(apiErr(why), ErrCredentials) {
		kind = ErrCredentials
	}
	text, _, _ := strings.Cut(said(why), "\n") // a joined context error
	return &apiError{text: "mash: " + closedForGood + " (" + text + ")" + known, kind: kind, cause: why}
}
