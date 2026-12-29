package delivery

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bogworks/mash/internal/spool"
)

// DeliveryState is the Endpoint's state of hook delivery: the spool, the wakes and the hook state. Holding
// (holding.go) works on it. Its zero value is ready but for spoolReq and rec, which Init makes and inits. It holds
// mutexes and atomics: never copy it.
type DeliveryState struct {
	// The hook hand-over (hook.go): nil until SetSpool; since is when this session began, so only a hook run in this
	// session switches delivery to the spool.
	Spool *spool.Spool
	Since time.Time
	// onSpoolBound runs inside SetSpoolContext, under the spool lock, once the spool is bound to this session.
	onSpoolBound func()
	// fromStart: the session counts as hooked from the start (SpoolFromStart).
	FromStart bool
	// noChannel: the host takes no channel delivery, so mail is held, never channel-delivered (NoChannel).
	noChannel bool
	// untilBound: noChannel ends when a late BindSpool succeeds (NoChannelUntilBound).
	untilBound bool
	// Fault and faultOn: the spool failure report of fail-closed delivery (spoolrequired.go); spoolReq carries a late BindSpool to the deliver loop.
	Fault    SpoolFault
	FaultOn  bool
	SpoolReq chan SpoolBind

	// Hl is the hookless detector's state (delivery/hookless.go), guarded by its own mutex: tool calls and the read tool reach
	// it from other goroutines than Run's.
	Hl HooklessDetector
	// Rec writes the session record and counts the mail wakes (delivery/recorder.go).
	Rec Recorder

	// WakeStart is when serve took the spool; lastWake when any wake (idle, urgent or backlog) last woke the session (zero: never). Neither
	// survives a restart (hook.go, wakeBacklog).
	WakeStart, LastWake time.Time
	// WakeNoAt is when the inbox count last found no backlog for the backlog wake (hook.go, wakeBacklog).
	WakeNoAt time.Time
	// wakeNo is the no kept for a held set while it stands (hook.go, wakeBacklog).
	wakeNo wakeNo
	// WakeMu guards the wake's cached reading of the inbox and its one in-flight read (hook.go, wakeReading).
	WakeMu       sync.Mutex
	wakeCached   wakeResult
	WakeInFlight bool
	wakeCtx      context.Context // cancelled by Close (wakeContext)
	wakeCancel   context.CancelFunc
	// WakeRead replaces the wake's read of the inbox (tests that stall or fake it); nil is the real read, waitingNow.
	WakeRead func(now time.Time) (WaitingReading, bool)

	HeldN  atomic.Int32 // held count as of the last settle pass; read by tests
	headMu sync.Mutex   // guards the stream-headroom cache (streamHasHeadroom)
	headAt time.Time
	headOK bool
}

// Init makes the channel a late BindSpool is sent on and what wakes the session record's writer. OpenClientWith calls
// it.
func (d *DeliveryState) Init() {
	d.SpoolReq = make(chan SpoolBind)
	d.Rec.Init()
}

// BindRequests is where a late BindSpool arrives. The deliver loop receives from it and calls ServeBind.
func (d *DeliveryState) BindRequests() <-chan SpoolBind { return d.SpoolReq }

// NoteSpoolFault records that the spool is failing with err and reports it once per spell. It does nothing unless
// ReportSpoolFaults was called.
func (d *DeliveryState) NoteSpoolFault(err error) {
	if !d.FaultOn || err == nil {
		return
	}
	d.Fault.Note(err)
}

type SpoolBind struct {
	Ctx       context.Context // the caller's: the lock wait ends with it, so a stalled hook cannot hold the loop
	S         spool.Spool
	Owner     string
	FromStart bool
	Res       chan error
}
