package endpoint

import (
	"context"
	"log"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/render"
)

func (e *Endpoint) holding() delivery.Holding {
	return delivery.Holding{DeliveryState: &e.delivery, Core: holdingCore{e}}
}

// holdingCore is the Endpoint as HoldCore.
type holdingCore struct{ e *Endpoint }

func (c holdingCore) HoldsLease() bool { return c.e.holdsLease() }
func (c holdingCore) MayAck() bool     { return c.e.mayAck(delivery.Pending{}) }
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

func (c holdingCore) StreamBytes(ctx context.Context) (bytes, max uint64, err error) {
	return streamBytes(ctx, c.e)
}
