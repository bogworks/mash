package endpoint

import (
	"context"
	"time"

	"github.com/bogworks/mash/internal/delivery"
)

// RecordHookState writes the session record when it has changed (delivery.Recorder.Record).
func (e *Endpoint) RecordHookState() { e.recordHookState(e.serveCtx()) }

func (e *Endpoint) recordHookState(ctx context.Context) {
	e.delivery.Rec.Record(ctx, &e.delivery.Hl, recordCore{e})
}

// recordHookStates records until ctx ends, and then clears the record (delivery.Recorder.RecordEach).
func (e *Endpoint) recordHookStates(ctx context.Context) {
	e.delivery.Rec.RecordEach(ctx, &e.delivery.Hl, recordCore{e})
}

// clearHookState removes the session record when it is this serve's own (delivery.Recorder.Clear).
func (e *Endpoint) clearHookState() { e.delivery.Rec.Clear(&e.delivery.Hl, recordCore{e}) }

// recordCore is the Endpoint as delivery.Recorder asks of it (delivery.RecordCore).
type recordCore struct{ e *Endpoint }

func (c recordCore) HoldsLease() bool                 { return c.e.holdsLease() }
func (c recordCore) Scanning() bool                   { return c.e.scanning.Load() }
func (c recordCore) TrafficSample() *delivery.Traffic { return c.e.trafficSnap.Load() }
func (c recordCore) CleanupLockWait() time.Duration   { return cleanupLockWait }

func (c recordCore) Logger() func(string, ...any) {
	if c.e.log == nil {
		return nil
	}
	return c.e.log.Printf
}

// holdsLease is true while this serve holds the endpoint: always without a lease (tests, no-lease mode), otherwise until
// the lease is reported lost (a flag, no round trip).
func (e *Endpoint) holdsLease() bool { return !e.leaseGone.Load() }

// cleanupLockWait is the longest serve's shutdown cleanup waits for the spool lock.
var cleanupLockWait = time.Second

// serveCtx is the context of the Run in progress (Background before one): the spool lock waits that happen while serve
// runs follow it.
func (e *Endpoint) serveCtx() context.Context {
	if p := e.runCtx.Load(); p != nil {
		return *p
	}
	return context.Background()
}
