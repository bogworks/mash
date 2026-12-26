package endpoint

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/bogworks/mash/internal/delivery"
)

// NoteChannelWrites tells the endpoint that serve has written its n-th mail wake, at at. It records them in
// the hook record, at most once per wake, from the recorder's own goroutine: it never waits for the spool.
func (e *Endpoint) NoteChannelWrites(n int64, at time.Time) {
	next := &chanWrites{n: n, at: at}
	for {
		cur := e.delivery.chanSnap.Load()
		if cur != nil && cur.n >= n { // a later call with a lower count came out of order: keep the larger
			break
		}
		if e.delivery.chanSnap.CompareAndSwap(cur, next) {
			break
		}
	}
	select {
	case e.delivery.chanKick <- struct{}{}:
	default: // a record is already due
	}
}

// ChannelWrites is how many mail wakes serve has written since it started, and when the last was (zero if none).
func (e *Endpoint) ChannelWrites() (int64, time.Time) {
	c := e.delivery.chanSnap.Load()
	if c == nil || c.n == 0 {
		return 0, time.Time{}
	}
	return c.n, c.at.UTC()
}

// chanWrites is the count of mail wakes and the time of the last, kept as one value so that they are read
// together.
type chanWrites struct {
	n  int64
	at time.Time
}

// HookState is this session's hook state now: HookRan, HookNotRun, HookSuspected, HookDegraded or HookRefused. Before the
// spool is bound no hook can have run.
func (e *Endpoint) HookState() string {
	sp, since, bound, _ := e.delivery.hl.Binding()
	if !bound {
		return delivery.HookNotRun
	}
	return delivery.HookStateOf(sp, since, e.delivery.hl.State(time.Time{}))
}

// MainHookRan reports whether a hook of the main session itself has run since the spool was bound. A subagent's hook
// (which also makes HookState say ran) does not count.
func (e *Endpoint) MainHookRan() bool {
	sp, since, bound, _ := e.delivery.hl.Binding()
	return bound && sp.HookedSince(since)
}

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

// StorageState is StorageOK or StorageFailing for the folder this session spools to: failing when serve reports the
// folder it requires as failing, or when a try at writing to it fails now. Before the spool is bound there is no folder.
func (e *Endpoint) StorageState() string {
	sp, _, bound, unbound := e.delivery.hl.Binding()
	if !bound && unbound != "" {
		return delivery.StorageFailing
	}
	if _, failing := e.SpoolFaultLine(); failing || (bound && !sp.Writable()) {
		return delivery.StorageFailing
	}
	return delivery.StorageOK
}

// RecordHookState writes the detectors' state to the spool when it differs from what was last written (the mail
// folder's state with it). It does nothing before the spool is bound. A folder that cannot be written cannot take the
// record either, so a failed write is not an error.
func (e *Endpoint) RecordHookState() { e.recordHookState(e.serveCtx()) }

func (e *Endpoint) recordHookState(ctx context.Context) {
	sp, since, bound, _ := e.delivery.hl.Binding()
	if !bound {
		return
	}
	// Only the serve that holds the endpoint writes, and under the spool's lock, so a serve losing the lease cannot
	// overwrite the record of the one that took it over. A serve that does not hold it forgets what it wrote: if it
	// regains the lease, the record is rewritten.
	if !e.holdsLease() {
		e.delivery.hookRecorded.Store(nil)
		return
	}
	unlock, err := sp.LockContext(ctx)
	if err != nil {
		return
	}
	unlock = sync.OnceFunc(unlock) // released early before the log line below
	defer unlock()
	// Serve's shutdown clear (clearHookState, run from recordHookStates once Run's context is cancelled) removes the
	// record under this lock. LockContext can still succeed on a cancelled context when the lock is free, so a late
	// caller (the stored-mail scan's deferred RecordHookState, a tool call) would write the record back after the clear.
	// Checking under the lock rules that out.
	if ctx.Err() != nil {
		return
	}
	if !e.holdsLease() { // the lease may have been lost while waiting for the lock
		e.delivery.hookRecorded.Store(nil)
		return
	}
	// What is on disk must be this serve's own record, or the cache is stale (another serve's record, or none: removed
	// by a clear).
	own := false
	if b, found := sp.HookState(); found {
		var cur delivery.HookRecord
		own = json.Unmarshal(b, &cur) == nil && cur.PID == strconv.Itoa(os.Getpid())
	}
	if !own {
		e.delivery.hookRecorded.Store(nil)
	}
	rec := delivery.HookRecord{Since: since, PID: strconv.Itoa(os.Getpid()), Scanning: e.scanning.Load()}
	rec.Host, _ = os.Hostname()
	rec.Start, _ = procStart(os.Getpid())
	if tr := e.trafficSnap.Load(); tr != nil {
		cp := *tr
		rec.Traffic = &cp
	}
	n, at := e.ChannelWrites()
	rec.ChannelWrites = &n // always, 0 included: a record without it is from a serve that did not count
	if n > 0 {
		rec.LastChannelWrite = &at
	}
	// The detector's state as it stands: no call is ending now, so none is supplied (a synthetic call time would make one
	// real call followed by HookGrace look like a second call that never happened).
	switch e.delivery.hl.State(time.Time{}) {
	case delivery.HooklessProven:
		rec.Hooks = delivery.HookDegraded
	case delivery.HooklessSuspected:
		rec.Hooks = delivery.HookSuspected
	}
	kb, _ := json.Marshal(rec) // without At: the key of what was last written
	if last := e.delivery.hookRecorded.Load(); last != nil && *last == string(kb) {
		return
	}
	rec.At = time.Now().UTC()
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err = sp.NoteHookState(b); err != nil {
		unlock() // a print to a blocked terminal does not return: it must not keep the spool locked
		if e.log != nil && e.delivery.recFailLogged.CompareAndSwap(false, true) {
			e.log.Printf("session record: %v (a status at a shell cannot show this session's state)", err)
		}
		return
	}
	e.delivery.recFailLogged.Store(false)
	key := string(kb)
	e.delivery.hookRecorded.Store(&key)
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

// recordEvery is how often serve looks for a change in what it records (a hook run is read from the spool itself).
var recordEvery = 2 * time.Second

func (e *Endpoint) recordHookStates(ctx context.Context) {
	t := time.NewTicker(recordEvery)
	defer t.Stop()
	defer e.clearHookState() // serve stops here when it no longer holds the endpoint (lease lost) or is shutting down
	for {
		e.recordHookState(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-e.delivery.chanKick:
		}
	}
}

// clearHookState removes the record when it is this serve's own: a newer serve of the session may already have written its
// own, which stays. The spool's lock is held across the check and the removal.
func (e *Endpoint) clearHookState() {
	sp, _, bound, _ := e.delivery.hl.Binding()
	if !bound {
		return
	}
	// Runs once serve is stopping, so the wait is bounded and not the run's: a hook stalled holding the lock must not keep
	// serve from exiting. A wait that times out leaves the record as a crash would, and a reader already tolerates it
	// (SessionOnDisk checks that the recorded pid still exists).
	ctx, cancel := context.WithTimeout(context.Background(), cleanupLockWait)
	defer cancel()
	unlock, err := sp.LockContext(ctx)
	if err != nil {
		return
	}
	defer unlock()
	if b, found := sp.HookState(); found {
		var rec delivery.HookRecord
		if json.Unmarshal(b, &rec) == nil && rec.PID != strconv.Itoa(os.Getpid()) {
			return
		}
		_ = sp.NoteHookState(nil)
	}
	e.delivery.hookRecorded.Store(nil)
}

// NoHookSinceWake is delivery.NoHookSinceWake for this session, whose serve has written writes mail wakes, the last at
// last. Before the spool is bound it is false: there is no record of hook runs to read.
func (e *Endpoint) NoHookSinceWake(writes int64, last time.Time) bool {
	sp, _, bound, _ := e.delivery.hl.Binding()
	return bound && delivery.NoHookSinceWake(sp, e.HookState(), writes, last, time.Now())
}
