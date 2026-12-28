package endpoint

import (
	"context"
	"errors"
	"time"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/store"
)

// spoolBatch is holding.spoolBatch, with what the spool would not take delivered by the channel.
func (e *Endpoint) spoolBatch(deliver Deliverer, show []delivery.Pending, h *delivery.Held, seen *seenSet) {
	if rest := e.Delivery().SpoolBatch(show, h, seen); len(rest) > 0 {
		e.deliverBatch(deliver, rest, seen)
	}
}

// streamBytes reads the inbox stream's stored bytes and its byte limit. A package var so tests can fake it.
var streamBytes = func(ctx context.Context, e *Endpoint) (bytes, max uint64, err error) {
	if e.js == nil {
		return 0, 0, errors.New("no stream handle")
	}
	st, err := e.js.Stream(ctx, e.ident.InboxStream())
	if err != nil {
		return 0, 0, err
	}
	info, err := st.Info(ctx)
	if err != nil {
		return 0, 0, err
	}
	max = uint64(store.InboxMaxBytes)
	if info.Config.MaxBytes > 0 {
		max = uint64(info.Config.MaxBytes)
	}
	return info.State.Bytes, max, nil
}

// ackTimeout bounds the wait for the server to confirm an ack, and the wait of a lease release for the Confirms in
// progress.
var ackTimeout = 2 * time.Second
