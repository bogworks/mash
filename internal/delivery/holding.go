package delivery

import (
	"context"
	"log"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/msgref"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/spool"
)

// Holding, settling and waking are methods of holding, which reaches the core only through HoldCore (ADR 0302).

// Holding is the delivery state and the core it works for. It is a value: copies share the state.
type Holding struct {
	*DeliveryState
	Core HoldCore
}

// HoldCore is what holding asks of the core.
type HoldCore interface {
	// HoldsLease is the flag alone; mayAck confirms the lease live.
	HoldsLease() bool
	// MayAck reuses a confirmation made a moment ago unless fresh, which reads the lease now.
	MayAck(fresh bool) bool
	// DropUnleased naks, and does not return, the mail that may not be delivered now.
	DropUnleased([]Pending) []Pending
	// BeforeAck runs before the ack of a drained message (the crash tests' failpoint).
	BeforeAck(seq uint64)
	// RecordDelivered records p as delivered, before anything acks it.
	RecordDelivered(Pending)
	// Waking is the count of unread waking mail; wakes reports whether m is such mail.
	Waking() WakingCount
	Wakes(m render.Mail) bool
	// The inbox: hasInbox is false without a connection to read it with.
	HasInbox() bool
	ReadWaiting(context.Context) (InboxWaiting, error)
	StreamBytes(context.Context) (bytes, max uint64, err error)
	// BindInbox ties the core's refusal records to the inbox stream as it is now, asked of the server, and returns the
	// identity of that stream. SetSpoolContext calls it under the spool lock.
	BindInbox(context.Context) (stream string, err error)
	// ServeContext is the context of the run in progress (Background before one).
	ServeContext() context.Context

	Config() *config.Config
	Logger() *log.Logger
	AckTimeout() time.Duration
	CleanupLockWait() time.Duration
}

// WakingCount is what holding tells and asks the waking count (wakingTracker).
type WakingCount interface {
	Counted(spool.Ref) bool
	Promote(spool.Ref)
	Listed(spool.Ref)
	Done(spool.Ref)
}

// seenMarks is what holding tells the deliver loop's seen set.
type seenMarks interface {
	Mark(Pending)
	Forget(Pending)
}

// InboxWaiting is what a read of the inbox's new mail says of the mail waiting.
type InboxWaiting struct {
	Waiting      int
	Oldest       time.Time
	Dropped      map[uint64]bool // sequences the count leaves out
	Partial      bool            // the read was not complete
	ShownWaiting int             // waiting messages among those read
}

type Pending struct {
	Mail render.Mail
	Msg  Handle
	Wire int    // the stored subject and headers, as delivery.WireSize counts them; kept with msg
	Key  string // (user, nonce) of signed mail, for de-duplication
	Ts   string // the signed timestamp of signed mail, to tell a copy from a re-send
	// Again: judge handed this key on before, so this may be a copy: it counts as judged once dedupe decides.
	Again bool
}

// ReleaseOnQuit is the end of the deliver loop. When the lease is gone, what the loop still holds (the gathered batch,
// the queue, mail held for a hook) is nak'd at once, so the new holder is redelivered it now rather than after the
// ack wait; none of it is acked. With the lease held it does nothing: that mail waits out the ack wait, as it always did.
func (d Holding) ReleaseOnQuit(h *Held, batch []Pending, queue <-chan Pending) {
	if d.Core.HoldsLease() {
		return
	}
	d.Core.DropUnleased(batch)
	// Cleanup after quit: a fresh short bound, so a stalled hook holding the lock cannot keep serve from exiting.
	ctx, cancel := context.WithTimeout(context.Background(), d.Core.CleanupLockWait())
	defer cancel()
	h.Ctx = ctx
	for {
		select {
		case p := <-queue:
			d.Core.DropUnleased([]Pending{p})
		default:
			d.DropHeld(h)
			return
		}
	}
}

// DropHeld forgets the mail held for a hook once this endpoint no longer holds the lease, acking none of it. Its waiting
// spool file is removed (so a hook cannot show what the holder will deliver again), it leaves the held counts and the
// seen set, and it is nak'd so the holder's consumer is redelivered it at once. A message a hook has already drained
// keeps its tombstone and is simply no longer tracked.
func (d Holding) DropHeld(h *Held) {
	if len(h.Msgs) == 0 || d.Core.HoldsLease() {
		return
	}
	if d.Spool != nil {
		u, err := d.Spool.LockContext(h.lockCtx())
		if err != nil {
			d.Core.Logger().Printf("spool: %v", err)
			return // retried at the next tick
		}
		defer u()
	}
	n := 0
	for seq, p := range h.Msgs {
		if d.Spool != nil {
			if err := d.Spool.Discard(seq); err != nil {
				d.Core.Logger().Printf("%v", err)
				continue
			}
		}
		_ = p.Msg.Nak() // not an ack: redelivered to the holder at once, not after the ack wait
		h.Bytes -= len(p.Mail.Body)
		h.Stored -= storedSize(p)
		delete(h.Msgs, seq)
		delete(h.At, seq)
		delete(h.Rung, seq)
		delete(h.Listed, seq)
		delete(h.Fails, seq)
		if h.Seen != nil {
			h.Seen.Forget(p)
		}
		h.full = false
		d.Core.Waking().Done(seq)
		n++
	}
	if n > 0 {
		d.Core.Logger().Printf("dropped %d held message(s) unacked (the lease was lost); the next holder is redelivered them", n)
	}
}

// lockCtx is the context a held-mail spool lock wait follows.
func (h *Held) lockCtx() context.Context {
	if h.Ctx == nil {
		return context.Background()
	}
	return h.Ctx
}

// refOf is the reference of m in the spool.
func refOf(m render.Mail) msgref.Ref { return msgref.Ref{Stream: m.Stream, Seq: m.Seq} }

// FormatMsgRef is r as a person reads it.
func FormatMsgRef(r msgref.Ref) string { return render.Num(r.Stream, r.Seq) }
