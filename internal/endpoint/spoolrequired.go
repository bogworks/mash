package endpoint

import (
	"context"
	"fmt"
	"sync"

	"github.com/bogworks/mash/internal/spool"
)

// Fail-closed delivery (MASH_SPOOL_REQUIRED). The caller sets NoChannel, so mail the spool cannot take is held
// unacked in the inbox, never delivered by the channel. This file adds what makes that visible and recoverable: a spool
// fault that is reported, not routed around, and a spool that can be bound after Run has started.

// spoolFault is the spool failure in force, for the status tool and the report callback.
type spoolFault struct {
	mu     sync.Mutex
	err    string
	report func(msg string) // called once when a fault starts
}

// ReportSpoolFaults registers report, called with the plain-text notice each time a spool fault starts (not again for
// the same spell), and makes a spool write failure a held message instead of a channel fallback. Call it before Run.
func (e *Endpoint) ReportSpoolFaults(report func(msg string)) {
	e.delivery.fault.mu.Lock()
	e.delivery.fault.report = report
	e.delivery.fault.mu.Unlock()
	e.delivery.faultOn = true
}

// SpoolFaultText is the notice for a spool failing with err.
func SpoolFaultText(err error) string {
	return fmt.Sprintf("mail is being held unacked in the inbox because the spool is failing: %v; read it with the inbox and read tools; it is delivered once the spool recovers", err)
}

// NoteSpoolFault records that the spool is failing with err and reports it once per spell. It does nothing unless
// ReportSpoolFaults was called.
func (e *Endpoint) NoteSpoolFault(err error) {
	if !e.delivery.faultOn || err == nil {
		return
	}
	e.delivery.fault.mu.Lock()
	first := e.delivery.fault.err == ""
	e.delivery.fault.err = err.Error()
	report := e.delivery.fault.report
	e.delivery.fault.mu.Unlock()
	if first && report != nil {
		report(SpoolFaultText(err))
	}
}

// ClearSpoolFault ends the spell: the spool works again.
func (e *Endpoint) ClearSpoolFault() {
	e.delivery.fault.mu.Lock()
	e.delivery.fault.err = ""
	e.delivery.fault.mu.Unlock()
}

// SpoolFaultLine is the status tool's line for a failing spool. ok is false when the spool is not failing, and always
// when fail-closed delivery is off.
func (e *Endpoint) SpoolFaultLine() (line string, ok bool) {
	e.delivery.fault.mu.Lock()
	defer e.delivery.fault.mu.Unlock()
	if e.delivery.fault.err == "" {
		return "", false
	}
	return "spool: FAILING - " + SpoolFaultText(fmt.Errorf("%s", e.delivery.fault.err)), true
}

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
