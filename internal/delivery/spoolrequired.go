package delivery

import (
	"context"

	"github.com/bogworks/mash/internal/spool"
)

// Fail-closed delivery (MASH_SPOOL_REQUIRED). The caller sets NoChannel, so mail the spool cannot take is held
// unacked in the inbox, never delivered by the channel. This file adds what makes that visible and recoverable: a spool
// fault that is reported, not routed around, and a spool that can be bound after Run has started.

// ReportSpoolFaults registers report, called with the plain-text notice each time a spool fault starts (not again for
// the same spell), and makes a spool write failure a held message instead of a channel fallback. Call it before Run.
func (d *DeliveryState) ReportSpoolFaults(report func(msg string)) {
	d.Fault.OnStart(report)
	d.FaultOn = true
}

// ClearSpoolFault ends the spell: the spool works again.
func (d *DeliveryState) ClearSpoolFault() { d.Fault.Clear() }

// SpoolFaultLine is the status tool's line for a failing spool. ok is false when the spool is not failing, and always
// when fail-closed delivery is off.
func (d *DeliveryState) SpoolFaultLine() (line string, ok bool) { return d.Fault.Line() }

// BindSpool does SetSpool later, once Run has started: the deliver loop makes the call, since it is the only reader of
// the spool. With fromStart it then does SpoolFromStart, and a bound spool ends the fault. It returns SetSpool's error,
// or ctx's when the loop is not running.
func (d *DeliveryState) BindSpool(ctx context.Context, s spool.Spool, owner string, fromStart bool) error {
	req := SpoolBind{Ctx: ctx, S: s, Owner: owner, FromStart: fromStart, Res: make(chan error, 1)}
	select {
	case d.SpoolReq <- req:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.Res:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
