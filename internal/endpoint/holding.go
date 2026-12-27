package endpoint

import (
	"context"
	"log"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/spool"
)

// Holding, settling and waking are methods of holding, which reaches the core only through holdCore (ADR 0302).

// holding is the delivery state and the core it works for. It is a value: copies share the state.
type holding struct {
	*deliveryState
	core holdCore
}

func (e *Endpoint) holding() holding { return holding{&e.delivery, holdingCore{e}} }

// holdCore is what holding asks of the core.
type holdCore interface {
	// holdsLease is the flag alone; mayAck confirms the lease live.
	holdsLease() bool
	mayAck() bool
	// dropUnleased naks, and does not return, the mail that may not be delivered now.
	dropUnleased([]pending) []pending
	// beforeAck runs before the ack of a drained message (the crash tests' failpoint).
	beforeAck(seq uint64)
	// recordDelivered records p as delivered, before anything acks it.
	recordDelivered(pending)
	// waking is the count of unread waking mail; wakes reports whether m is such mail.
	waking() wakingCount
	wakes(m render.Mail) bool
	// The inbox: hasInbox is false without a connection to read it with.
	hasInbox() bool
	readWaiting(context.Context) (inboxWaiting, error)
	streamBytes(context.Context) (bytes, max uint64, err error)

	config() *config.Config
	logger() *log.Logger
	ackTimeout() time.Duration
	cleanupLockWait() time.Duration
}

// wakingCount is what holding tells and asks the waking count (wakingTracker).
type wakingCount interface {
	counted(spool.Ref) bool
	promote(spool.Ref)
	listed(spool.Ref)
	done(spool.Ref)
}

// seenMarks is what holding tells the deliver loop's seen set.
type seenMarks interface {
	mark(pending)
	forget(pending)
}

// inboxWaiting is what a read of the inbox's new mail says of the mail waiting.
type inboxWaiting struct {
	waiting      int
	oldest       time.Time
	dropped      map[uint64]bool // sequences the count leaves out
	partial      bool            // the read was not complete
	shownWaiting int             // waiting messages among those read
}

// holdingCore is the Endpoint as holdCore.
type holdingCore struct{ e *Endpoint }

func (c holdingCore) holdsLease() bool                   { return c.e.holdsLease() }
func (c holdingCore) mayAck() bool                       { return c.e.mayAck(pending{}) }
func (c holdingCore) dropUnleased(b []pending) []pending { return c.e.dropUnleased(b) }
func (c holdingCore) recordDelivered(p pending)          { c.e.recordDeliveredBatch([]pending{p}) }
func (c holdingCore) waking() wakingCount                { return c.e.waking }
func (c holdingCore) wakes(m render.Mail) bool           { return c.e.wakes(m) }
func (c holdingCore) hasInbox() bool                     { return c.e.js != nil }
func (c holdingCore) config() *config.Config             { return &c.e.cfg }
func (c holdingCore) logger() *log.Logger                { return c.e.log }
func (c holdingCore) ackTimeout() time.Duration          { return ackTimeout }
func (c holdingCore) cleanupLockWait() time.Duration     { return cleanupLockWait }

func (c holdingCore) beforeAck(seq uint64) {
	if c.e.failBeforeAck != nil {
		c.e.failBeforeAck(seq)
	}
}

func (c holdingCore) readWaiting(ctx context.Context) (inboxWaiting, error) {
	r, err := c.e.readInbox(ctx, InboxQuery{OnlyNew: true})
	return inboxWaiting{waiting: r.State.Waiting, oldest: r.State.OldestWaiting, dropped: r.dropped, partial: r.Partial,
		shownWaiting: r.shownWaiting}, err
}

func (c holdingCore) streamBytes(ctx context.Context) (bytes, max uint64, err error) {
	return streamBytes(ctx, c.e)
}
