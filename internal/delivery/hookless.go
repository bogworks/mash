package delivery

import (
	"context"
	"sync"
	"time"

	"github.com/bogworks/mash/internal/msgref"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/spool"
)

// Sessions whose hooks never run (ADR 0041). A session spooled from the start holds mail until a hook shows it, and a
// hook is the only thing that drains. If mash's hooks never run there (disableAllHooks, allowManagedHooksOnly, the
// plugin's hooks not loaded, every hook refused as another session's), re-waking cannot help: each wake costs a model
// turn that shows a summary line and no mail. Two signals, both only while no main-session hook has run since this
// serve bound the spool:
//
//   - suspected: HooklessWakes wakes have been sent with no hook run. The re-wake backoff stops; a new waking message
//     still rings once. Nothing is acked.
//   - proven: two mash tool calls, ended at least HookGrace apart, after the bind, and still no hook. A PostToolUse
//     hook runs after every successful tool call, so the first call's hook would have run by the second. As suspected,
//     plus the wake line says to read each message with the read tool, and that tool then marks the message drained
//     (MarkRead), so serve acks it: the model has seen the body.
//
// A hook of this session's own subagent (the spool's .alive) or of the main session (.hooked) ends both states. A hook
// refused as another session's writes neither, so for delivery that session is hookless.
var (
	// HookGrace is how far apart two tool calls must end before no hook run between them means the hooks do not run:
	// above the plugin's 10 s hook timeout. A knob for tests.
	HookGrace = 12 * time.Second
	// HooklessWakes is how many wakes with no hook run make a session suspected hookless. A knob for tests.
	HooklessWakes = 3
)

// HooklessReadHint ends the wake line of a session proven hookless.
const HooklessReadHint = "mash's hooks are not running in this session; read each message with the read tool (#seq)."

// Hookless is how sure serve is that no mash hook runs in this session.
type Hookless int

const (
	HooklessNone      Hookless = iota // a hook has run, or too little is known
	HooklessSuspected                 // HooklessWakes wakes and no hook run
	HooklessProven                    // two tool calls HookGrace apart and no hook run
)

// HooklessDetector is the detector's state, shared by Run's goroutine (settleHeld), the tool calls (ToolCalled,
// MarkRead) and the status tool. All of it is guarded by mu. Its zero value is ready. It holds a mutex: never copy it.
type HooklessDetector struct {
	mu        sync.Mutex
	sp        spool.Spool
	since     time.Time
	bound     bool   // Bind has run
	unbound   string // why the spool could not be bound ("" if it could, or serve has not tried)
	armed     bool   // FromStart has run
	first     time.Time
	last      time.Time
	wakes     int
	announced bool // the proven notice has gone out
}

// Bind starts the detector on the spool bound to this session at since.
func (h *HooklessDetector) Bind(sp spool.Spool, since time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sp, h.since, h.bound, h.unbound = sp, since, true, ""
}

// NoteUnbound records that serve could not bind the spool; a later bind clears it.
func (h *HooklessDetector) NoteUnbound(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unbound = err.Error()
}

// FromStart says that the session counts as hooked from the start: only then is there anything to detect.
func (h *HooklessDetector) FromStart() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.armed = true
}

// State is the current verdict. extra, when not zero, is a tool call that is ending now and not yet recorded.
// A hook run since the bind ends the spell: its counts start again.
func (h *HooklessDetector) State(extra time.Time) Hookless {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.bound || !h.armed {
		return HooklessNone
	}
	if h.sp.HookedSince(h.since) || h.sp.AliveSince(h.since) {
		h.first, h.last, h.wakes, h.announced = time.Time{}, time.Time{}, 0, false
		return HooklessNone
	}
	first, last := h.first, h.last
	if !extra.IsZero() && !extra.Before(h.since) {
		if first.IsZero() {
			first = extra
		}
		if extra.After(last) {
			last = extra
		}
	}
	switch {
	case !first.IsZero() && last.Sub(first) >= HookGrace:
		return HooklessProven
	case h.wakes >= HooklessWakes:
		return HooklessSuspected
	}
	return HooklessNone
}

// Noticed reports whether the proven state's wake has been sent.
func (h *HooklessDetector) Noticed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.announced
}

// Woke counts a wake sent. proven: it was the proven state's, so the notice has gone out.
func (h *HooklessDetector) Woke(proven bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wakes++
	if proven {
		h.announced = true
	}
}

// Binding is the spool the detector was bound to and since when; bound is false before that, and unbound then says why
// the spool could not be bound ("" if serve has not tried).
func (h *HooklessDetector) Binding() (sp spool.Spool, since time.Time, bound bool, unbound string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sp, h.since, h.bound, h.unbound
}

// Wakes is how many wakes have been sent with no hook run.
func (h *HooklessDetector) Wakes() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.wakes
}

// ToolCalled records that one of this session's mash tool calls ended at at. Call it when the call returns: a hook
// runs after the call, so only a call that has ended can show that its hook did not run. Calls before the spool was
// bound are not the evidence of this serve.
func (h *HooklessDetector) ToolCalled(at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.bound || !h.armed || at.Before(h.since) {
		return
	}
	if h.first.IsZero() {
		h.first = at
	}
	if at.After(h.last) {
		h.last = at
	}
}

// MarkRead marks a held message drained, so serve acks it, once the read tool has shown the model its body, in two
// cases. (1) The message was listed in a hook's digest and not yet read (ADR 0046): in every mode, since a digest
// never drains what it lists, the read is what makes it seen. (2) The session is proven hookless and the message is
// waiting in the spool: no hook will show it. In every other state it does nothing, and the message stays held until
// a hook shows it. It reports whether it drained. Call it only after a successful Read; the inbox tool never calls it.
// lockCtx gives the context the wait for the spool lock follows, and logf takes what went wrong.
func (h *HooklessDetector) MarkRead(seq msgref.Ref, lockCtx func() context.Context, logf func(format string, args ...any)) bool {
	sp, _, bound, _ := h.Binding()
	if !bound {
		return false
	}
	// A cheap look before the lock: most reads are of a message that is neither listed nor held.
	listed := sp.IsListed(seq)
	// No extra time: the call that is reading has been recorded (ToolCalled), and the time its result took to write
	// is not a second call.
	if !listed && h.State(time.Time{}) != HooklessProven {
		return false
	}
	// Under the spool lock, as a hook's drain is: the message is either waiting or already drained.
	unlock, err := sp.LockContext(lockCtx())
	if err != nil {
		logf("read #%s: %v", render.Num(seq.Stream, seq.Seq), err)
		return false
	}
	defer unlock()
	if !sp.Has(seq) || sp.IsDrained(seq) {
		return false
	}
	if err := sp.Drained(seq); err != nil {
		logf("read #%s: marking it drained: %v", render.Num(seq.Stream, seq.Seq), err)
		return false
	}
	return true
}

// HookState is this session's hook state now: HookRan, HookNotRun, HookSuspected, HookDegraded or HookRefused. Before the
// spool is bound no hook can have run.
func (h *HooklessDetector) HookState() string {
	sp, since, bound, _ := h.Binding()
	if !bound {
		return HookNotRun
	}
	return HookStateOf(sp, since, h.State(time.Time{}))
}

// MainHookRan reports whether a hook of the main session itself has run since the spool was bound. A subagent's hook
// (which also makes HookState say ran) does not count.
func (h *HooklessDetector) MainHookRan() bool {
	sp, since, bound, _ := h.Binding()
	return bound && sp.HookedSince(since)
}

// StorageState is StorageOK or StorageFailing for the folder this session spools to: failing when fault reports the
// folder serve requires as failing, or when a try at writing to it fails now. Before the spool is bound there is no folder.
func (h *HooklessDetector) StorageState(fault *SpoolFault) string {
	sp, _, bound, unbound := h.Binding()
	if !bound && unbound != "" {
		return StorageFailing
	}
	if _, failing := fault.Line(); failing || (bound && !sp.Writable()) {
		return StorageFailing
	}
	return StorageOK
}

// NoHookSinceWake is NoHookSinceWake for this session, whose serve has written writes mail wakes, the last at
// last. Before the spool is bound it is false: there is no record of hook runs to read.
func (h *HooklessDetector) NoHookSinceWake(writes int64, last time.Time) bool {
	sp, _, bound, _ := h.Binding()
	return bound && NoHookSinceWake(sp, h.HookState(), writes, last, time.Now())
}
