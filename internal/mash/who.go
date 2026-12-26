package mash

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sapsdk/discovery"
)

// The mash command turns these checks of discovery on for its process; a program that uses this package gets the same
// ones, so that Who and Ask count the answers that the command counts.
func init() {
	endpoint.EnableVerifiedDiscovery(func(subject string, md map[string]string, hasRecord bool, user, owner, account string) (string, bool) {
		return discovery.Verify(discovery.Registration{Subject: subject, Metadata: md},
			discovery.Directory{HasRecord: hasRecord, User: user, Owner: owner, Account: account})
	})
}

// maxAsks ends the asking on a connection that is lost again each time.
const maxAsks = 5

// askAnew runs ask, and again while the connection was made anew during it: the request or its answers may then be lost.
// ask reports whether its result is good all the same. lost: the last result cannot be relied on.
func (e *Endpoint) askAnew(ctx context.Context, ask func() (good bool, err error)) (lost bool, err error) {
	for n := 1; ; n++ {
		// ConnState, not the NATS client: that could wait for its lock.
		_, before := e.ep.ConnState()
		good, err := ask()
		down, after := e.ep.ConnState()
		changed := after != before
		switch {
		case good:
			return false, err
		case !changed:
			return n > 1 && ctx.Err() != nil, err // cut short while asking again
		case n == maxAsks || ctx.Err() != nil || e.closed.Load() || down:
			return true, err
		}
	}
}

func (e *Endpoint) who(ctx context.Context) ([]Peer, error) {
	caller := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.callTimeout)
		defer cancel()
	}
	if err := caller.Err(); err != nil && !e.closed.Load() {
		return nil, fmt.Errorf("mash: the context had ended before Who started: %w", err)
	}
	// The core's probes and loads may run beside each other, but a slower load could put back what a newer one dropped.
	select {
	case e.whoTurn <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("mash: the context ended while Who waited for another Who: %w", ctx.Err())
	}
	if e.closed.Load() {
		<-e.whoTurn
		return nil, errClosed
	}
	type asked struct {
		lost  bool
		err   error
		peers []Peer
	}
	r, ok := beside(ctx, func() asked {
		// Given back when the load has ended, also an abandoned one.
		defer func() { <-e.whoTurn }()
		lost, err := e.askAnew(ctx, func() (bool, error) { return false, e.ep.Reload(ctx) })
		return asked{lost, err, e.peers()}
	})
	if !ok {
		r = asked{err: ctx.Err()}
	}
	lost, err := r.lost, r.err
	var waiting *endpoint.PresenceWaitError
	switch {
	case e.closed.Load():
		return nil, errClosed
	// The wait for who is online does not notice a lost connection: it would report everyone offline.
	case e.ep.Down():
		return nil, e.downDuring(cmp.Or(errors.Join(err, ctx.Err()), nats.ErrDisconnected))
	case lost && !errors.Is(ctx.Err(), context.Canceled):
		return nil, &apiError{text: "mash: " + cannotReach + ": the connection was lost while Who asked who is online, " +
			"and there was no time to ask again", kind: ErrUnreachable,
			cause: errors.Join(err, ctx.Err(), nats.ErrDisconnected)}
	case lost && err == nil:
		return nil, fmt.Errorf("mash: the context ended while Who asked who is online: %w", ctx.Err())
	// The caller ended the wait: that says nothing of the server. Who's own time limit is judged below.
	case err != nil && caller.Err() != nil:
		return nil, &apiError{text: "mash: the context ended while Who asked who is online: " + caller.Err().Error(),
			cause: fmt.Errorf("%w: %w", caller.Err(), err)}
	// call_timeout ended the wait for answers, after the server had given the directory.
	case errors.As(err, &waiting):
		return nil, &apiError{text: "mash: the time (call_timeout) ran out while Who waited for the answers to who is " +
			"online; give the context a later deadline", cause: err}
	case err != nil:
		return nil, apiErr(err)
	}
	return r.peers, nil
}

// peers are the endpoints of this one's owner, as the last load left them.
func (e *Endpoint) peers() []Peer {
	var out []Peer
	for _, p := range e.ep.Who() {
		if r := p.Record; r.Owner == e.owner {
			out = append(out, Peer{Address: r.Owner + "." + r.Group + "." + r.Instance, Description: r.Description,
				Online: p.Online})
		}
	}
	return out
}
