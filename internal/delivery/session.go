package delivery

import (
	"context"
	"time"

	"github.com/bogworks/mash/internal/msgref"
)

// What a caller asks of this session's delivery. The hook record and the channel-write counts are the Recorder's; the
// hook and storage states are the HooklessDetector's.

// Record writes the session record when it has changed (Recorder.Record).
func (d *DeliveryState) Record(ctx context.Context, c RecordCore) { d.Rec.Record(ctx, &d.Hl, c) }

// RecordEach records until ctx ends, and then clears the record (Recorder.RecordEach).
func (d *DeliveryState) RecordEach(ctx context.Context, c RecordCore) {
	d.Rec.RecordEach(ctx, &d.Hl, c)
}

// ClearRecord removes the session record when it is this serve's own (Recorder.Clear).
func (d *DeliveryState) ClearRecord(c RecordCore) { d.Rec.Clear(&d.Hl, c) }

// NoteChannelWrites says that serve has written its n-th mail wake, at at (Recorder).
func (d *DeliveryState) NoteChannelWrites(n int64, at time.Time) { d.Rec.NoteChannelWrites(n, at) }

// ChannelWrites is how many mail wakes serve has written since it started, and when the last was (zero if none).
func (d *DeliveryState) ChannelWrites() (int64, time.Time) { return d.Rec.ChannelWrites() }

// HookState is this session's hook state now (HooklessDetector.HookState).
func (d *DeliveryState) HookState() string { return d.Hl.HookState() }

// MainHookRan reports whether a hook of the main session itself has run since the spool was bound.
func (d *DeliveryState) MainHookRan() bool { return d.Hl.MainHookRan() }

// ToolCalled records that one of this session's mash tool calls ended at at (HooklessDetector.ToolCalled).
func (d *DeliveryState) ToolCalled(at time.Time) { d.Hl.ToolCalled(at) }

// Hookless reports whether no hook runs in this session, counting the call being made now as one that ends now, and
// how many wakes have been sent with no hook run. Used by the status tool.
func (d *DeliveryState) Hookless() (Hookless, int) {
	st := d.Hl.State(time.Now())
	return st, d.Hl.Wakes()
}

// MarkRead marks a held message drained, so serve acks it, once the read tool has shown the model its body, when
// delivery says it was seen only so (HooklessDetector.MarkRead). It reports whether it drained. Call it only after a
// successful Read; the inbox tool never calls it.
func (d Holding) MarkRead(seq msgref.Ref) bool {
	return d.Hl.MarkRead(seq, d.Core.ServeContext, d.Core.Logger().Printf)
}

// NoteSpoolUnbound records that serve could not create or bind the spool folder, so StorageState says failing until a
// later bind succeeds. It changes nothing about delivery.
func (d *DeliveryState) NoteSpoolUnbound(err error) {
	if err != nil {
		d.Hl.NoteUnbound(err)
	}
}

// StorageState is StorageOK or StorageFailing (HooklessDetector.StorageState).
func (d *DeliveryState) StorageState() string { return d.Hl.StorageState(&d.Fault) }

// NoHookSinceWake is the package's NoHookSinceWake for this session, whose serve has written writes mail wakes, the
// last at last. Before the spool is bound it is false: there is no record of hook runs to read.
func (d *DeliveryState) NoHookSinceWake(writes int64, last time.Time) bool {
	return d.Hl.NoHookSinceWake(writes, last)
}

// SharedLaunchTokenWarning is logged when the launch token of a session is also that of the session holding the lease.
const SharedLaunchTokenWarning = "MASH_LAUNCH_TOKEN is shared with the session holding the lease; hooks cannot tell the two sessions apart (use a fresh value per launch)"
