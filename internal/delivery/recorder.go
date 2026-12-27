package delivery

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bogworks/mash/internal/proc"
)

// RecordCore is what the Recorder asks of the core about the serve whose session it records.
type RecordCore interface {
	// HoldsLease is true while this serve holds the endpoint. It is a flag: no round trip.
	HoldsLease() bool
	// Scanning is true while serve checks the stored mail before it delivers any.
	Scanning() bool
	// TrafficSample is the last hour's traffic as of the last sample; nil before there are figures.
	TrafficSample() *Traffic
	// Logger takes what went wrong; nil when there is nowhere to say it.
	Logger() func(format string, args ...any)
	// CleanupLockWait is the longest Clear waits for the spool lock.
	CleanupLockWait() time.Duration
}

// Recorder writes and clears a serve's HookRecord, and counts its mail wakes. The zero value records, but nothing wakes
// it until Init has run. It holds atomics: never copy it.
type Recorder struct {
	// recorded is what Record last wrote, without its time.
	recorded atomic.Pointer[string]
	// writes is how many mail wakes serve has written to its client and when the last was, as one snapshot (nil for
	// none); kick wakes RecordEach to write them into the record. failLogged is true while a failed record write has
	// been logged and none has succeeded since.
	writes     atomic.Pointer[chanWrites]
	kick       chan struct{}
	failLogged atomic.Bool
}

// Init makes what NoteChannelWrites wakes RecordEach with. Call it before either.
func (r *Recorder) Init() { r.kick = make(chan struct{}, 1) }

// NoteChannelWrites tells the recorder that serve has written its n-th mail wake, at at. It records them in
// the hook record, at most once per wake, from RecordEach's goroutine: it never waits for the spool.
func (r *Recorder) NoteChannelWrites(n int64, at time.Time) {
	next := &chanWrites{n: n, at: at}
	for {
		cur := r.writes.Load()
		if cur != nil && cur.n >= n { // a later call with a lower count came out of order: keep the larger
			break
		}
		if r.writes.CompareAndSwap(cur, next) {
			break
		}
	}
	select {
	case r.kick <- struct{}{}:
	default: // a record is already due
	}
}

// ChannelWrites is how many mail wakes serve has written since it started, and when the last was (zero if none).
func (r *Recorder) ChannelWrites() (int64, time.Time) {
	c := r.writes.Load()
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

// Record writes the detectors' state to the spool when it differs from what was last written (the mail
// folder's state with it). It does nothing before the spool is bound. A folder that cannot be written cannot take the
// record either, so a failed write is not an error.
func (r *Recorder) Record(ctx context.Context, hl *HooklessDetector, c RecordCore) {
	sp, since, bound, _ := hl.Binding()
	if !bound {
		return
	}
	// Only the serve that holds the endpoint writes, and under the spool's lock, so a serve losing the lease cannot
	// overwrite the record of the one that took it over. A serve that does not hold it forgets what it wrote: if it
	// regains the lease, the record is rewritten.
	if !c.HoldsLease() {
		r.recorded.Store(nil)
		return
	}
	unlock, err := sp.LockContext(ctx)
	if err != nil {
		return
	}
	unlock = sync.OnceFunc(unlock) // released early before the log line below
	defer unlock()
	// Serve's shutdown clear (Clear, run from RecordEach once Run's context is cancelled) removes the
	// record under this lock. LockContext can still succeed on a cancelled context when the lock is free, so a late
	// caller (the stored-mail scan's deferred RecordHookState, a tool call) would write the record back after the clear.
	// Checking under the lock rules that out.
	if ctx.Err() != nil {
		return
	}
	if !c.HoldsLease() { // the lease may have been lost while waiting for the lock
		r.recorded.Store(nil)
		return
	}
	// What is on disk must be this serve's own record, or the cache is stale (another serve's record, or none: removed
	// by a clear).
	own := false
	if b, found := sp.HookState(); found {
		var cur HookRecord
		own = json.Unmarshal(b, &cur) == nil && cur.PID == strconv.Itoa(os.Getpid())
	}
	if !own {
		r.recorded.Store(nil)
	}
	rec := HookRecord{Since: since, PID: strconv.Itoa(os.Getpid()), Scanning: c.Scanning()}
	rec.Host, _ = os.Hostname()
	rec.Start, _ = proc.Start(os.Getpid())
	if tr := c.TrafficSample(); tr != nil {
		cp := *tr
		rec.Traffic = &cp
	}
	n, at := r.ChannelWrites()
	rec.ChannelWrites = &n // always, 0 included: a record without it is from a serve that did not count
	if n > 0 {
		rec.LastChannelWrite = &at
	}
	// The detector's state as it stands: no call is ending now, so none is supplied (a synthetic call time would make one
	// real call followed by HookGrace look like a second call that never happened).
	switch hl.State(time.Time{}) {
	case HooklessProven:
		rec.Hooks = HookDegraded
	case HooklessSuspected:
		rec.Hooks = HookSuspected
	}
	kb, _ := json.Marshal(rec) // without At: the key of what was last written
	if last := r.recorded.Load(); last != nil && *last == string(kb) {
		return
	}
	rec.At = time.Now().UTC()
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err = sp.NoteHookState(b); err != nil {
		unlock() // a print to a blocked terminal does not return: it must not keep the spool locked
		if logf := c.Logger(); logf != nil && r.failLogged.CompareAndSwap(false, true) {
			logf("session record: %v (a status at a shell cannot show this session's state)", err)
		}
		return
	}
	r.failLogged.Store(false)
	key := string(kb)
	r.recorded.Store(&key)
}

// RecordEvery is how often serve looks for a change in what it records (a hook run is read from the spool itself).
var RecordEvery = 2 * time.Second

// RecordEach records until ctx ends, every RecordEvery and after a mail wake, and then clears the record.
func (r *Recorder) RecordEach(ctx context.Context, hl *HooklessDetector, c RecordCore) {
	t := time.NewTicker(RecordEvery)
	defer t.Stop()
	defer r.Clear(hl, c) // serve stops here when it no longer holds the endpoint (lease lost) or is shutting down
	for {
		r.Record(ctx, hl, c)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.kick:
		}
	}
}

// Clear removes the record when it is this serve's own: a newer serve of the session may already have written its
// own, which stays. The spool's lock is held across the check and the removal.
func (r *Recorder) Clear(hl *HooklessDetector, c RecordCore) {
	sp, _, bound, _ := hl.Binding()
	if !bound {
		return
	}
	// Runs once serve is stopping, so the wait is bounded and not the run's: a hook stalled holding the lock must not keep
	// serve from exiting. A wait that times out leaves the record as a crash would, and a reader already tolerates it
	// (SessionOnDisk checks that the recorded pid still exists).
	ctx, cancel := context.WithTimeout(context.Background(), c.CleanupLockWait())
	defer cancel()
	unlock, err := sp.LockContext(ctx)
	if err != nil {
		return
	}
	defer unlock()
	if b, found := sp.HookState(); found {
		var rec HookRecord
		if json.Unmarshal(b, &rec) == nil && rec.PID != strconv.Itoa(os.Getpid()) {
			return
		}
		_ = sp.NoteHookState(nil)
	}
	r.recorded.Store(nil)
}
