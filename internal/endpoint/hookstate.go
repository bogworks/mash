package endpoint

import (
	"context"
	"time"

	"github.com/bogworks/mash/internal/delivery"
)

// What the Endpoint says of its session's delivery. The hook record and the channel-write counts are
// delivery.Recorder's; the hook and storage states are delivery.HooklessDetector's.

// NoteChannelWrites tells the endpoint that serve has written its n-th mail wake, at at (delivery.Recorder).
func (e *Endpoint) NoteChannelWrites(n int64, at time.Time) { e.delivery.rec.NoteChannelWrites(n, at) }

// ChannelWrites is how many mail wakes serve has written since it started, and when the last was (zero if none).
func (e *Endpoint) ChannelWrites() (int64, time.Time) { return e.delivery.rec.ChannelWrites() }

// HookState is this session's hook state now (delivery.HooklessDetector.HookState).
func (e *Endpoint) HookState() string { return e.delivery.hl.HookState() }

// MainHookRan reports whether a hook of the main session itself has run since the spool was bound.
func (e *Endpoint) MainHookRan() bool { return e.delivery.hl.MainHookRan() }

// ToolCalled records that one of this session's mash tool calls ended at at (delivery.HooklessDetector.ToolCalled).
func (e *Endpoint) ToolCalled(at time.Time) { e.delivery.hl.ToolCalled(at) }

// Hookless reports whether no hook runs in this session, counting the call being made now as one that ends now, and
// how many wakes have been sent with no hook run. Used by the status tool.
func (e *Endpoint) Hookless() (delivery.Hookless, int) {
	st := e.delivery.hl.State(time.Now())
	return st, e.delivery.hl.Wakes()
}

// MarkRead marks a held message drained, so serve acks it, once the read tool has shown the model its body, when
// delivery says it was seen only so (delivery.HooklessDetector.MarkRead). It reports whether it drained. Call it only
// after a successful Read; the inbox tool never calls it.
func (e *Endpoint) MarkRead(seq MsgRef) bool {
	return e.delivery.hl.MarkRead(seq, e.serveCtx, e.log.Printf)
}

// NoteSpoolUnbound records that serve could not create or bind the spool folder, so StorageState says failing until a
// later bind succeeds. It changes nothing about delivery.
func (e *Endpoint) NoteSpoolUnbound(err error) {
	if err != nil {
		e.delivery.hl.NoteUnbound(err)
	}
}

// StorageState is delivery.StorageOK or delivery.StorageFailing (delivery.HooklessDetector.StorageState).
func (e *Endpoint) StorageState() string { return e.delivery.hl.StorageState(&e.delivery.fault) }

// RecordHookState writes the session record when it has changed (delivery.Recorder.Record).
func (e *Endpoint) RecordHookState() { e.recordHookState(e.serveCtx()) }

func (e *Endpoint) recordHookState(ctx context.Context) {
	e.delivery.rec.Record(ctx, &e.delivery.hl, recordCore{e})
}

// recordHookStates records until ctx ends, and then clears the record (delivery.Recorder.RecordEach).
func (e *Endpoint) recordHookStates(ctx context.Context) {
	e.delivery.rec.RecordEach(ctx, &e.delivery.hl, recordCore{e})
}

// clearHookState removes the session record when it is this serve's own (delivery.Recorder.Clear).
func (e *Endpoint) clearHookState() { e.delivery.rec.Clear(&e.delivery.hl, recordCore{e}) }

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

// lockCtx is the context a held-mail spool lock wait follows.
func (h *held) lockCtx() context.Context {
	if h.ctx == nil {
		return context.Background()
	}
	return h.ctx
}

// NoHookSinceWake is delivery.NoHookSinceWake for this session, whose serve has written writes mail wakes, the last at
// last. Before the spool is bound it is false: there is no record of hook runs to read.
func (e *Endpoint) NoHookSinceWake(writes int64, last time.Time) bool {
	return e.delivery.hl.NoHookSinceWake(writes, last)
}
