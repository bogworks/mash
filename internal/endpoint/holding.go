package endpoint

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/render"
)

// Delivery is how this endpoint's mail reaches its session: the caller sets the spool and its rules there and reads
// the session's hook and storage state from it. Make the settings before Run.
func (e *Endpoint) Delivery() delivery.Holding {
	return delivery.Holding{DeliveryState: &e.delivery, Core: holdingCore{e}}
}

// holdingCore is the Endpoint as HoldCore.
type holdingCore struct{ e *Endpoint }

func (c holdingCore) HoldsLease() bool { return c.e.holdsLease() }
func (c holdingCore) MayAck(fresh bool) bool {
	if fresh {
		c.e.live.mu.Lock()
		c.e.live.res = 0 // forget what was confirmed
		c.e.live.mu.Unlock()
	}
	return c.e.mayAck(delivery.Pending{})
}
func (c holdingCore) DropUnleased(b []delivery.Pending) []delivery.Pending {
	return c.e.dropUnleased(b)
}
func (c holdingCore) RecordDelivered(p delivery.Pending) {
	c.e.recordDeliveredBatch([]delivery.Pending{p})
}
func (c holdingCore) Waking() delivery.WakingCount   { return c.e.waking }
func (c holdingCore) Wakes(m render.Mail) bool       { return c.e.wakes(m) }
func (c holdingCore) HasInbox() bool                 { return c.e.js != nil }
func (c holdingCore) Config() *config.Config         { return &c.e.cfg }
func (c holdingCore) Logger() *log.Logger            { return c.e.log }
func (c holdingCore) AckTimeout() time.Duration      { return ackTimeout }
func (c holdingCore) CleanupLockWait() time.Duration { return cleanupLockWait }

func (c holdingCore) BeforeAck(seq uint64) {
	if c.e.failBeforeAck != nil {
		c.e.failBeforeAck(seq)
	}
}

func (c holdingCore) ReadWaiting(ctx context.Context) (delivery.InboxWaiting, error) {
	r, err := c.e.readInbox(ctx, InboxQuery{OnlyNew: true})
	return delivery.InboxWaiting{Waiting: r.State.Waiting, Oldest: r.State.OldestWaiting, Dropped: r.dropped, Partial: r.Partial,
		ShownWaiting: r.shownWaiting}, err
}

// ServeContext is the Endpoint's serveCtx.
func (c holdingCore) ServeContext() context.Context { return c.e.serveCtx() }

// BindInbox reads the inbox stream and binds the refusal records to it.
func (c holdingCore) BindInbox(ctx context.Context) (string, error) {
	e := c.e
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Asked for here, never taken from a read made earlier (e.inbox may hand back one a one-shot client prefetched):
	// a stream recreated since, while this session waited for the lease, would bind the spool to the old identity,
	// keep its tombstones, and ack new mail unshown (codex H1 on #121). It is the one stream-info request serve's
	// startup makes, so it adds no wave.
	st, err := e.js.Stream(ctx, e.ident.InboxStream())
	if err != nil {
		return "", fmt.Errorf("mash: inbox: %w", err)
	}
	info := st.CachedInfo() // the response to the request just made
	e.bindInfo.Store(info)
	if e.cfg.StateDir != "" { // whatever accept_unverified is: a recorded refusal stays refused. No request: the info is in hand
		if _, err := e.bindRefusalsTo(streamIdentity(info)); err != nil {
			e.log.Printf("refused-mail count not tied to the inbox stream: %v", err)
		}
	}
	return info.Config.Name + "@" + info.Created.UTC().Format(time.RFC3339Nano), nil
}

func (c holdingCore) StreamBytes(ctx context.Context) (bytes, max uint64, err error) {
	return streamBytes(ctx, c.e)
}
