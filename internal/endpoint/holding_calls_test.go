package endpoint

import (
	"context"
	"time"

	"github.com/bogworks/mash/internal/delivery"
)

// The tests call holding's methods on the Endpoint.

func (e *Endpoint) settleHeld(deliver Deliverer, h *held) { e.holding().settleHeld(deliver, h) }
func (e *Endpoint) dropHeld(h *held)                      { e.holding().dropHeld(h) }
func (e *Endpoint) healHeld(h *held)                      { e.holding().healHeld(h) }
func (e *Endpoint) ack(p pending)                         { e.holding().ack(p) }
func (e *Endpoint) putEntry(p pending) (bool, error)      { return e.holding().putEntry(p) }

func (e *Endpoint) releaseOnQuit(h *held, batch []pending, queue <-chan pending) {
	e.holding().releaseOnQuit(h, batch, queue)
}

func (e *Endpoint) wakeBacklog(deliver Deliverer, h *held, hl delivery.Hookless) {
	e.holding().wakeBacklog(deliver, h, hl)
}

func (e *Endpoint) waitingNow(now time.Time) (waitingReading, bool) {
	return e.holding().waitingNow(now)
}

func (e *Endpoint) streamHasHeadroom(ctx context.Context) bool {
	return e.holding().streamHasHeadroom(ctx)
}

func (e *Endpoint) idleWake() time.Duration { return e.holding().idleWake() }
