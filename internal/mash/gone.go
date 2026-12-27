package mash

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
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
	// These are the server's or the directory's own word on this call.
	case errors.Is(err, ErrCredentials), errors.Is(err, ErrNoEndpoint), errors.Is(err, ErrNotAllowed),
		errors.Is(err, ErrTooLarge):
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
