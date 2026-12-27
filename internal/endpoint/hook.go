package endpoint

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/spool"
	"github.com/bogworks/mash/internal/store"
)

// SetSpool hands delivery to s once a hook has run in this session (after this call). Call it before Run, and only
// once this serve holds the lease: owner is its owner record (host.Adapter.OwnerToken), which then owns the spool.
func (e *Endpoint) SetSpool(s spool.Spool, owner string) error {
	return e.SetSpoolContext(context.Background(), s, owner)
}

// SetSpoolContext is SetSpool that gives up when ctx ends: serve passes its own, so a connection that is reconnecting
// cannot hold up the exit after stdin closes.
func (e *Endpoint) SetSpoolContext(ctx context.Context, s spool.Spool, owner string) error {
	if err := s.Init(); err != nil {
		return err
	}
	// Hooks are excluded while the spool changes hands: one that passed its owner check before this rebind must not
	// drain the new session's mail (codex H1 on #21, round 7).
	unlock, err := s.LockContext(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	// Tombstones are keyed by stream sequence, which restarts when the stream is recreated: bind the spool to this
	// stream's identity so an old stream's tombstone never acks new mail (codex H1 on #21, round 2).
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Asked for here, never taken from a read made earlier (e.inbox may hand back one a one-shot client prefetched):
	// a stream recreated since, while this session waited for the lease, would bind the spool to the old identity,
	// keep its tombstones, and ack new mail unshown (codex H1 on #121). It is the one stream-info request serve's
	// startup makes, so it adds no wave.
	st, err := e.js.Stream(ctx, e.ident.InboxStream())
	if err != nil {
		return fmt.Errorf("mash: inbox: %w", err)
	}
	info := st.CachedInfo() // the response to the request just made
	e.bindInfo.Store(info)
	if e.cfg.StateDir != "" { // whatever accept_unverified is: a recorded refusal stays refused. No request: the info is in hand
		if _, err := e.bindRefusalsTo(streamIdentity(info)); err != nil {
			e.log.Printf("refused-mail count not tied to the inbox stream: %v", err)
		}
	}
	if err := s.BindStream("", info.Config.Name+"@"+info.Created.UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	// The previous session's waiting files are stale: the hook timestamp resets with this serve, so a later hook
	// would print them again while NATS redelivers the unacked mail. Clear them; the redelivery is spooled again or
	// channel-delivered, never both (codex M1 on #21).
	if err := s.ClearWaiting(); err != nil {
		return err
	}
	// Only the lease holder gets here: bind the spool to its session, so a waiting session's hooks (same endpoint)
	// cannot drain this one's mail (codex H1 on #21, round 3).
	if err := s.Own(owner); err != nil {
		return err
	}
	if e.delivery.OnSpoolBound != nil {
		e.delivery.OnSpoolBound() // under the lock this bind holds
	}
	e.delivery.Spool, e.delivery.Since = &s, time.Now()
	e.delivery.WakeStart = delivery.BacklogClock()
	e.delivery.Hl.Bind(s, e.delivery.Since)
	return nil
}

// OnSpoolBound sets fn to run inside SetSpoolContext while it holds the spool lock, once the spool is bound to this
// session: serve uses it to remove its lease-wait state at the moment it owns the spool (ADR 0092). Call it before
// SetSpoolContext.
func (e *Endpoint) OnSpoolBound(fn func()) { e.delivery.OnSpoolBound = fn }

// SpoolFromStart counts the session as hooked from the start: with a spool set, mail is spooled from the first message,
// as if a hook had already run, and nothing is acked unless a hook drained it. Call it only once SetSpool has succeeded
// (without a spool the channel still delivers, as before), and before Run. A spool that will not take a message still
// falls back to the channel unless NoChannel is set.
func (e *Endpoint) SpoolFromStart() { e.delivery.FromStart = true; e.delivery.Hl.FromStart() }

// NoChannel marks the host as taking no channel delivery (host.Adapter.SpoolsFromStart): mail is held unacked in the
// inbox instead of delivered, when there is no spool or the spool will not take it, because the channel's ack would
// mean "seen", which this host never sees. Call it before SetSpool and Run.
func (e *Endpoint) NoChannel() { e.delivery.NoChannel = true }

// spoolBatch is holding.spoolBatch, with what the spool would not take delivered by the channel.
func (e *Endpoint) spoolBatch(deliver Deliverer, show []delivery.Pending, h *delivery.Held, seen *seenSet) {
	if channel := e.holding().SpoolBatch(show, h, seen); len(channel) > 0 {
		e.deliverBatch(deliver, channel, seen)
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
