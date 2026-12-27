package mash

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/store"
)

// keptStopWait bounds Close's wait for the keeping of the name to end.
const keptStopWait = 2 * time.Second

var errNotHeld = &apiError{text: "mash: this Endpoint does not hold its name; call Hold first", cause: ErrNotHeld}

func (e *Endpoint) hold(ctx context.Context) error {
	if e.closed.Load() {
		return errClosed
	}
	// Looked at first: the select below would pick by chance.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mash: the context had ended before Hold started: %w", err)
	}
	caller := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.callTimeout)
		defer cancel()
	}
	select {
	case e.holdTurn <- struct{}{}:
	case <-e.life.Done():
		return errClosed
	case <-ctx.Done():
		return ownLimit(caller, ctx, fmt.Errorf("mash: the context ended while Hold waited for another Hold: %w",
			ctx.Err()))
	}
	// The value, not errors.Is: a lost name can answer ErrNotHeld too, and is not taken again.
	if err := e.holding(); err != errNotHeld {
		<-e.holdTurn
		return err // nil: it holds already
	}
	// Close ends it too.
	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(e.life, cancel)()
	err, ok := beside(actx, func() error {
		// Given back when take has ended, also an abandoned one.
		defer func() { <-e.holdTurn }()
		return e.take(ctx, actx)
	})
	switch {
	case ok:
		return ownLimit(caller, ctx, err)
	case e.holding() == nil:
		return nil // it took the name before ctx ended
	}
	err = e.holdError(ctx, fmt.Errorf("the context ended while Hold took the name: %w", ctx.Err()))
	return ownLimit(caller, ctx, err)
}

// take takes the name, shows the program online and starts to keep the name. After an error nothing is held. The caller
// has holdTurn. actx is ctx, ended by Close as well.
func (e *Endpoint) take(ctx, actx context.Context) error {
	// No session identity: a program never takes the name over from a living one.
	if err := e.ep.TakeName(actx); err != nil {
		return e.holdError(ctx, err)
	}
	// The service and its heartbeat last as long as the Endpoint; until they have started, ctx ends them too.
	beat, stopBeat := context.WithCancel(e.life)
	inTime := context.AfterFunc(ctx, stopBeat)
	// Both can stick in the program's log, so ctx's end gives them up. A service registered after that stops itself:
	// beat has ended then.
	type started struct {
		rcv *endpoint.Receiver
		err error
	}
	s, ok := beside(actx, func() started {
		// Live prompts are admitted only from a sender in the directory.
		if err := e.ep.LoadDirectory(actx); err != nil {
			return started{err: err}
		}
		// No service when this was given up, or for a name that is lost already.
		if err := actx.Err(); err != nil || e.ep.NameLost() {
			return started{err: err}
		}
		err := e.ep.StartServiceAs(beat,
			endpoint.Agent{Name: "mash", Description: "mash program: " + e.ep.Display()}, nil)
		if err != nil || e.ep.NameLost() {
			return started{err: err}
		}
		// One that is still under way when this is given up registers nothing after DropName.
		rcv, err := e.ep.StartReceiving(actx)
		switch {
		case e.ep.NameLost():
			return started{} // told below, by KeepName
		case err != nil:
			return started{err: receivingError(err)}
		}
		return started{rcv: rcv}
	})
	err := s.err
	if !ok {
		err = actx.Err()
	}
	if !inTime() && err == nil {
		err = ctx.Err()
	}
	kept := make(chan struct{})
	if err == nil {
		// Hold gives up only after ctx or the Endpoint ended, and then looks at kept under holdMu. So a take that it gave
		// up on holds nothing, unless it got here first, which Hold then sees.
		e.holdMu.Lock()
		switch {
		case e.closed.Load():
			err = errClosed
		case ctx.Err() != nil:
			err = ctx.Err()
		case e.ep.NameLost():
			// Lost while the directory loaded or the service started: KeepName returns why at once. Its context
			// must not end, or it may return nil.
			err = e.ep.KeepName(context.WithoutCancel(actx))
		default:
			e.kept, e.rcv = kept, s.rcv
		}
		e.holdMu.Unlock()
	}
	if err != nil {
		stopBeat()
		out := e.holdError(ctx, err) // before DropName, which takes a while when the connection is down
		e.ep.DropName()
		return out
	}
	go e.keep(kept, stopBeat)
	return nil
}

// keep runs while the name is held. A name that is lost takes the service with it at once: two programs must not answer
// for one name.
func (e *Endpoint) keep(kept chan struct{}, stopBeat context.CancelFunc) {
	defer close(kept)
	defer stopBeat()
	err := e.ep.KeepName(e.life)
	if err == nil {
		return // Close
	}
	// Recorded first, so that no call sees the name as held while the service stops.
	lost := e.lossError(err)
	e.holdMu.Lock()
	e.lost = lost
	e.holdMu.Unlock()
	queued := e.prompts.end() // first: what still arrives is refused
	e.ep.StopService()
	e.refusePrompts(queued, notTaken)
}

// holding is nil while the name is held, else why a method that needs Hold cannot work.
func (e *Endpoint) holding() error {
	if e.closed.Load() {
		return errClosed
	}
	if e.door {
		return errThroughDoor // not errNotHeld: Hold would go on to take the name
	}
	e.holdMu.Lock()
	defer e.holdMu.Unlock()
	switch {
	case e.lost != nil:
		return e.lost
	case e.kept == nil:
		return errNotHeld
	}
	return nil
}

// holdError is err, from the core's taking of the name, as Hold returns it.
func (e *Endpoint) holdError(ctx context.Context, err error) error {
	var held *endpoint.LeaseHeldError
	var lost *endpoint.LeaseLostError
	switch {
	case e.closed.Load():
		return errClosed
	case errors.As(err, &held):
		return &apiError{text: e.heldText(held), kind: ErrNameHeld, cause: err}
	case errors.As(err, &lost), errors.Is(err, endpoint.ErrDeprovisioned):
		return e.lossError(err)
	}
	// The core names what it keeps the name in; a caller of this package knows nothing of it.
	if cause := errors.Unwrap(err); cause != nil && strings.HasPrefix(err.Error(), "mash: lease") {
		err = fmt.Errorf("taking the name: %w", cause)
	}
	end := ctx.Err()
	if e.ep.Down() { // not the NATS client: that could wait for its lock
		if end != nil && !errors.Is(err, end) {
			err = fmt.Errorf("the context ended while Hold took the name: %w (%v)", end, err)
		}
		return e.downDuring(err)
	}
	// With the connection up, a context that ended says nothing of the server. Only its own error is wrapped: the
	// service starts under a context of its own, so err may be a cancel where ctx had a deadline.
	if end != nil {
		return &apiError{text: "mash: the context ended while Hold took the name: " + end.Error(), cause: end}
	}
	return apiErr(err)
}

// heldText says who holds the name, as far as the server told. The values come from the server.
func (e *Endpoint) heldText(held *endpoint.LeaseHeldError) string {
	var who []string
	for _, v := range [][2]string{{"host ", held.Host}, {"pid ", held.PID}, {"since ", held.Since}} {
		if v[1] != "" && v[1] != "?" {
			who = append(who, v[0]+config.Clean(v[1]))
		}
	}
	text := "mash: another program holds the name " + e.ep.Display()
	if len(who) > 0 {
		text += " (" + strings.Join(who, ", ") + ")"
	}
	return fmt.Sprintf("%s; it is free when that program ends, and at most %d seconds after one was killed",
		text, int(store.LeaseTTL/time.Second))
}

// lossError words why the name was lost.
func (e *Endpoint) lossError(err error) error {
	var lost *endpoint.LeaseLostError
	switch {
	case errors.As(err, &lost):
		kind, why := ErrNameHeld, "another program took the name "+e.ep.Display()+" over"
		// No holder named: the core could not rule out that another had the name, and knows no more.
		if lost.Host == "" && lost.PID == "" {
			kind, why = ErrNotHeld, "the name "+e.ep.Display()+" was given up because another program may have used it"
		}
		return &apiError{text: "mash: " + why + "; Close this Endpoint and Open a new one", kind: kind, cause: err}
	case errors.Is(err, endpoint.ErrDeprovisioned):
		return &apiError{text: "mash: the endpoint " + e.ep.Display() + " was removed; ask the administrator",
			kind: ErrCredentials, cause: err}
	}
	return apiErr(err)
}

// close is Close, run once.
func (e *Endpoint) close() {
	e.endLife()              // a Hold in progress ends
	e.holdTurn <- struct{}{} // it is through, and none starts after
	// Before the connection closes. Not waited for without limit: the client may be stuck.
	queued := e.prompts.end()
	taken := e.prompts.unansweredTaken() // after end: none is taken from here on
	ctx, cancel := context.WithTimeout(context.Background(), refuseWait)
	defer cancel()
	beside(ctx, func() struct{} {
		e.refusePrompts(queued, notTaken)
		e.refusePrompts(taken, unanswered)
		return struct{}{}
	})
	e.ep.Close() // gives the name back
	e.holdMu.Lock()
	kept := e.kept
	e.holdMu.Unlock()
	if kept != nil {
		select {
		case <-kept:
		case <-time.After(keptStopWait):
		}
	}
}
