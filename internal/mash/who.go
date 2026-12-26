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

func (e *Endpoint) who(ctx context.Context) ([]Peer, error) {
	caller := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.callTimeout)
		defer cancel()
	}
	// The core's probes and loads may run beside each other, but a slower load could put back what a newer one dropped.
	select {
	case e.whoTurn <- struct{}{}:
		defer func() { <-e.whoTurn }()
	case <-ctx.Done():
		return nil, fmt.Errorf("mash: the context ended while Who waited for another Who: %w", ctx.Err())
	}
	if e.closed.Load() {
		return nil, errClosed
	}
	err := e.ep.Reload(ctx)
	switch {
	case e.closed.Load():
		return nil, errClosed
	// The wait for who is online does not notice a lost connection: it would report everyone offline.
	case !e.ep.Conn().IsConnected():
		return nil, e.downError(cmp.Or(errors.Join(err, ctx.Err()), nats.ErrDisconnected))
	// The caller ended the wait: that says nothing of the server. Who's own time limit is judged below.
	case err != nil && caller.Err() != nil:
		return nil, &apiError{text: "mash: the context ended while Who asked who is online: " + caller.Err().Error(),
			cause: fmt.Errorf("%w: %w", caller.Err(), err)}
	case err != nil:
		return nil, apiErr(err)
	}
	var out []Peer
	for _, p := range e.ep.Who() {
		if r := p.Record; r.Owner == e.owner {
			out = append(out, Peer{Address: r.Owner + "." + r.Group + "." + r.Instance, Description: r.Description,
				Online: p.Online})
		}
	}
	return out, nil
}
