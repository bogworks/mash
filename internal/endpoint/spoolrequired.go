package endpoint

import (
	"context"

	"github.com/bogworks/mash/internal/spool"
)

// Fail-closed delivery (MASH_SPOOL_REQUIRED). The caller sets NoChannel, so mail the spool cannot take is held
// unacked in the inbox, never delivered by the channel. This file adds what makes that visible and recoverable: a spool
// fault that is reported, not routed around, and a spool that can be bound after Run has started.

// ReportSpoolFaults registers report, called with the plain-text notice each time a spool fault starts (not again for
// the same spell), and makes a spool write failure a held message instead of a channel fallback. Call it before Run.
func (e *Endpoint) ReportSpoolFaults(report func(msg string)) {
	e.delivery.fault.OnStart(report)
	e.delivery.faultOn = true
}

// NoteSpoolFault records that the spool is failing with err and reports it once per spell. It does nothing unless
// ReportSpoolFaults was called.
func (e *Endpoint) NoteSpoolFault(err error) { e.delivery.noteSpoolFault(err) }

func (d *deliveryState) noteSpoolFault(err error) {
	if !d.faultOn || err == nil {
		return
	}
	d.fault.Note(err)
}

// ClearSpoolFault ends the spell: the spool works again.
func (e *Endpoint) ClearSpoolFault() { e.delivery.fault.Clear() }

// SpoolFaultLine is the status tool's line for a failing spool. ok is false when the spool is not failing, and always
// when fail-closed delivery is off.
func (e *Endpoint) SpoolFaultLine() (line string, ok bool) { return e.delivery.fault.Line() }

type spoolBind struct {
	ctx       context.Context // the caller's: the lock wait ends with it, so a stalled hook cannot hold the loop
	s         spool.Spool
	owner     string
	fromStart bool
	res       chan error
}

// BindSpool does SetSpool later, once Run has started: the deliver loop makes the call, since it is the only reader of
// the spool. With fromStart it then does SpoolFromStart, and a bound spool ends the fault. It returns SetSpool's error,
// or ctx's when the loop is not running.
func (e *Endpoint) BindSpool(ctx context.Context, s spool.Spool, owner string, fromStart bool) error {
	req := spoolBind{ctx: ctx, s: s, owner: owner, fromStart: fromStart, res: make(chan error, 1)}
	select {
	case e.delivery.spoolReq <- req:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.res:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// bindSpool runs on the deliver loop.
func (e *Endpoint) bindSpool(req spoolBind) {
	err := e.SetSpoolContext(req.ctx, req.s, req.owner)
	if err == nil {
		if req.fromStart {
			e.SpoolFromStart()
		}
		e.ClearSpoolFault()
	}
	req.res <- err
}
