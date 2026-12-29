package delivery

import (
	"context"
	"errors"
	"time"

	"github.com/bogworks/mash/internal/spool"
)

// Binding the spool to the session, and the settings a caller makes before delivery starts.

// SetSpool hands delivery to s once a hook has run in this session (after this call). Call it before Run, and only
// once this serve holds the lease: owner is its owner record (host.Adapter.OwnerToken), which then owns the spool.
func (d Holding) SetSpool(s spool.Spool, owner string) error {
	return d.SetSpoolContext(context.Background(), s, owner)
}

// SetSpoolContext is SetSpool that gives up when ctx ends: serve passes its own, so a connection that is reconnecting
// cannot hold up the exit after stdin closes.
func (d Holding) SetSpoolContext(ctx context.Context, s spool.Spool, owner string) error {
	return d.bindSpool(ctx, s, owner, false)
}

// bindSpool is SetSpoolContext; late is a bind made after Run has started (ServeBind).
func (d Holding) bindSpool(ctx context.Context, s spool.Spool, owner string, late bool) error {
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
	stream, err := d.Core.BindInbox(ctx)
	if err != nil {
		return err
	}
	// A late bind can come long after this serve lost its name, and the spool is then the new holder's: change
	// nothing in it. BindStream, ClearWaiting and Own all write there. A cached confirmation would miss a takeover
	// just made, so the lease is read here.
	if late && !d.Core.MayAck(true) {
		return errors.New("mash: this session's name is not confirmed held; the spool is left as it is")
	}
	if err := s.BindStream("", stream); err != nil {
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
	if d.onSpoolBound != nil {
		d.onSpoolBound() // under the lock this bind holds
	}
	d.Spool, d.Since = &s, time.Now()
	d.WakeStart = BacklogClock()
	d.Hl.Bind(s, d.Since)
	return nil
}

// LockSpool takes the lock of the spool in the state directory dir, which the hooks hold while they read and write
// there. It gives up when ctx ends.
func LockSpool(ctx context.Context, dir string) (unlock func(), err error) {
	return spool.Spool{Dir: dir}.LockContext(ctx)
}

// OnSpoolBound sets fn to run inside SetSpoolContext while it holds the spool lock, once the spool is bound to this
// session: serve uses it to remove its lease-wait state at the moment it owns the spool (ADR 0092). Call it before
// SetSpoolContext.
func (d *DeliveryState) OnSpoolBound(fn func()) { d.onSpoolBound = fn }

// SpoolFromStart counts the session as hooked from the start: with a spool set, mail is spooled from the first message,
// as if a hook had already run, and nothing is acked unless a hook drained it. Call it only once SetSpool has succeeded
// (without a spool the channel still delivers, as before), and before Run. A spool that will not take a message still
// falls back to the channel unless NoChannel is set.
func (d *DeliveryState) SpoolFromStart() { d.FromStart = true; d.Hl.FromStart() }

// NoChannel marks the host as taking no channel delivery (host.Adapter.SpoolsFromStart): mail is held unacked in the
// inbox instead of delivered, when there is no spool or the spool will not take it, because the channel's ack would
// mean "seen", which this host never sees. Call it before SetSpool and Run.
func (d *DeliveryState) NoChannel() { d.noChannel = true }

// NoChannelUntilBound is NoChannel that lasts until a BindSpool succeeds: the session is then as if the spool had been
// bound at start. For a host that takes channel events and is not under MASH_SPOOL_REQUIRED. Call it before Run.
func (d *DeliveryState) NoChannelUntilBound() { d.noChannel, d.untilBound = true, true }

// ServeBind answers a BindSpool request. The deliver loop calls it with its own context: the bind ends with the loop
// too, since the name may go to another serve while it waits for the lock or the server.
func (d Holding) ServeBind(loop context.Context, req SpoolBind) {
	ctx, cancel := context.WithCancel(req.Ctx)
	defer cancel()
	defer context.AfterFunc(loop, cancel)()
	err := d.bindSpool(ctx, req.S, req.Owner, true)
	if err == nil {
		if req.FromStart {
			d.SpoolFromStart()
		}
		d.ClearSpoolFault()
		if d.untilBound {
			d.noChannel, d.untilBound = false, false
		}
	}
	req.Res <- err
}
