package endpoint

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/bogworks/mash/internal/spool"
)

// The hook states of a session (mash status --detail, mash doctor): whether the agent host's hooks have delivered mail in
// it. They have the meanings 0.5.5's delivery line had.
const (
	HookRan       = "ran"       // a hook has run in this session
	HookNotRun    = "not_run"   // none has yet: normal until the first prompt or tool call
	HookSuspected = "suspected" // wakes were sent and no hook ran (Hookless suspected)
	HookDegraded  = "degraded"  // tool calls ended well apart and no hook ran (Hookless proven)
	HookRefused   = "refused"   // a hook ran, but was refused as another session's
)

// The storage words of a session: decided by whoever asks, by trying the folder (spool.Spool.Writable); nothing about
// storage is recorded.
const (
	StorageOK      = "ok"
	StorageFailing = "failing"
)

// HookRecord is what serve records in the spool (spool.NoteHookState) when its detectors change, so that mash status at
// the session's shell reads what the tool says. It holds no mail and no secret: the detector's verdict, when the serve
// bound the spool, and which serve wrote it. It exists only while that serve holds the endpoint: serve removes it when it
// stops holding it. At is when it was written.
type HookRecord struct {
	Hooks string `json:"hooks"` // "", HookSuspected or HookDegraded: what only serve knows
	// Scanning is true while serve checks the stored mail before it delivers any (malformed.go): status at a shell says not ready.
	Scanning bool      `json:"scanning,omitempty"`
	Since    time.Time `json:"since"`
	Host     string    `json:"host"`
	PID      string    `json:"pid"`
	Start    string    `json:"start,omitempty"`
	At       time.Time `json:"at"`
	// Traffic is the connection's last hour as of the serve's last sample (traffic.go); a shell shows it as the session's.
	Traffic *Traffic `json:"traffic,omitempty"`
	// ChannelWrites is how many mail wakes this serve has written to its client since it started, and
	// LastChannelWrite when the last was (nil for none). A write is not delivery: mash cannot see whether the client takes it.
	// ChannelWrites is nil in a record from a serve that did not count them; this serve always writes it, 0 included.
	ChannelWrites    *int64     `json:"channel_writes,omitempty"`
	LastChannelWrite *time.Time `json:"last_channel_write,omitempty"`
}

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

// hookStateOf is the hook state from the spool's own files and the detector's verdict. A hook run since the bind (the
// main session's or its subagent's) wins; then the detector's proven verdict, a refusal since the bind, and the
// suspected verdict, in the order 0.5.5's delivery line used.
func hookStateOf(sp spool.Spool, since time.Time, det Hookless) string {
	if at, ok := sp.LastHook(); (ok && !at.Before(since)) || sp.AliveSince(since) {
		return HookRan
	}
	if det == HooklessProven {
		return HookDegraded
	}
	if at, _, ok := sp.Refused(); ok && at.After(since) {
		return HookRefused
	}
	if det == HooklessSuspected {
		return HookSuspected
	}
	return HookNotRun
}

// HookState is this session's hook state now: HookRan, HookNotRun, HookSuspected, HookDegraded or HookRefused. Before the
// spool is bound no hook can have run.
func (e *Endpoint) HookState() string {
	e.delivery.hl.mu.Lock()
	sp, since, bound := e.delivery.hl.sp, e.delivery.hl.since, e.delivery.hl.bound
	e.delivery.hl.mu.Unlock()
	if !bound {
		return HookNotRun
	}
	return hookStateOf(sp, since, e.delivery.hl.state(time.Time{}))
}

// MainHookRan reports whether a hook of the main session itself has run since the spool was bound. A subagent's hook
// (which also makes HookState say ran) does not count.
func (e *Endpoint) MainHookRan() bool {
	e.delivery.hl.mu.Lock()
	sp, since, bound := e.delivery.hl.sp, e.delivery.hl.since, e.delivery.hl.bound
	e.delivery.hl.mu.Unlock()
	return bound && sp.HookedSince(since)
}

// NoteSpoolUnbound records that serve could not create or bind the spool folder, so StorageState says failing until a
// later bind succeeds. It changes nothing about delivery.
func (e *Endpoint) NoteSpoolUnbound(err error) {
	if err != nil {
		e.delivery.hl.noteUnbound(err)
	}
}

// StorageState is StorageOK or StorageFailing for the folder this session spools to: failing when serve reports the
// folder it requires as failing, or when a try at writing to it fails now. Before the spool is bound there is no folder.
func (e *Endpoint) StorageState() string {
	e.delivery.hl.mu.Lock()
	sp, bound, unbound := e.delivery.hl.sp, e.delivery.hl.bound, e.delivery.hl.unbound
	e.delivery.hl.mu.Unlock()
	if !bound && unbound != "" {
		return StorageFailing
	}
	if _, failing := e.SpoolFaultLine(); failing || (bound && !sp.Writable()) {
		return StorageFailing
	}
	return StorageOK
}

// RecordHookState writes the detectors' state to the spool when it differs from what was last written (the mail
// folder's state with it). It does nothing before the spool is bound. A folder that cannot be written cannot take the
// record either, so a failed write is not an error.
func (e *Endpoint) RecordHookState() { e.recordHookState(e.serveCtx()) }

func (e *Endpoint) recordHookState(ctx context.Context) {
	e.delivery.hl.mu.Lock()
	sp, since, bound := e.delivery.hl.sp, e.delivery.hl.since, e.delivery.hl.bound
	e.delivery.hl.mu.Unlock()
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
		var cur HookRecord
		own = json.Unmarshal(b, &cur) == nil && cur.PID == strconv.Itoa(os.Getpid())
	}
	if !own {
		e.delivery.hookRecorded.Store(nil)
	}
	rec := HookRecord{Since: since, PID: strconv.Itoa(os.Getpid()), Scanning: e.scanning.Load()}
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
	switch e.delivery.hl.state(time.Time{}) {
	case HooklessProven:
		rec.Hooks = HookDegraded
	case HooklessSuspected:
		rec.Hooks = HookSuspected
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
	e.delivery.hl.mu.Lock()
	sp, bound := e.delivery.hl.sp, e.delivery.hl.bound
	e.delivery.hl.mu.Unlock()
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
		var rec HookRecord
		if json.Unmarshal(b, &rec) == nil && rec.PID != strconv.Itoa(os.Getpid()) {
			return
		}
		_ = sp.NoteHookState(nil)
	}
	e.delivery.hookRecorded.Store(nil)
}

// WakeGrace is how long after a mail wake the lack of a hook run says nothing: a turn needs a moment to start, and
// its first hook a moment more.
const WakeGrace = 30 * time.Second

// noHookSinceWake is whether a mail wake was written, long enough ago, and no hook has run since: neither the main
// session's nor a subagent's. It says nothing when the hooks are degraded or refused: they are then the known problem.
// The session and a shell both decide with it, so that they agree.
func noHookSinceWake(sp spool.Spool, hooks string, writes int64, last, now time.Time) bool {
	if hooks == HookDegraded || hooks == HookRefused || writes <= 0 || last.IsZero() || now.Sub(last) < WakeGrace {
		return false
	}
	return !sp.HookedSince(last) && !sp.AliveSince(last)
}

// NoHookSinceWake is noHookSinceWake for this session, whose serve has written writes mail wakes, the last at
// last. Before the spool is bound it is false: there is no record of hook runs to read.
func (e *Endpoint) NoHookSinceWake(writes int64, last time.Time) bool {
	e.delivery.hl.mu.Lock()
	sp, bound := e.delivery.hl.sp, e.delivery.hl.bound
	e.delivery.hl.mu.Unlock()
	return bound && noHookSinceWake(sp, e.HookState(), writes, last, time.Now())
}

// DiskSession is what a shell knows about the session on this machine, all from one read of its serve's record.
type DiskSession struct {
	Hooks, Storage string
	// MainHook is true when a hook of the main session itself has run since the record's Since (what
	// Endpoint.MainHookRan says in the session).
	MainHook bool
	// Scanning is true while serve checks the stored mail before it delivers any (StoredScanRunning).
	Scanning bool
	// Traffic is the last hour as of serve's last sample (up to a minute old); nil before there are figures.
	Traffic *Traffic
	// ChannelWrites is how many mail wakes serve recorded as written, and LastChannelWrite when the last was
	// (zero if none). nil when the record has no count (a serve from before it was kept): nothing is known then, which is
	// not the same as none.
	ChannelWrites    *int64
	LastChannelWrite time.Time
	// NoHookSinceWake is what Endpoint.NoHookSinceWake says in the session.
	NoHookSinceWake bool
}

// SessionOnDisk is what mash status at a shell says about the session on this machine whose serve recorded its state in
// the spool. The storage word is decided here, by trying the folder. ok is false when no live serve of this machine
// recorded one (no session, or one that no longer holds the endpoint). The serve's process must still exist: a killed
// serve leaves its file behind.
func SessionOnDisk(sp spool.Spool) (DiskSession, bool) {
	rec, ok := liveRecord(sp)
	if !ok {
		return DiskSession{}, false
	}
	det := HooklessNone
	switch rec.Hooks {
	case HookDegraded:
		det = HooklessProven
	case HookSuspected:
		det = HooklessSuspected
	}
	d := DiskSession{Hooks: hookStateOf(sp, rec.Since, det), Storage: StorageOK, MainHook: sp.HookedSince(rec.Since),
		Scanning: rec.Scanning, Traffic: rec.Traffic, ChannelWrites: rec.ChannelWrites}
	if !sp.Writable() {
		d.Storage = StorageFailing
	}
	if rec.ChannelWrites != nil && rec.LastChannelWrite != nil {
		d.LastChannelWrite = rec.LastChannelWrite.UTC()
		d.NoHookSinceWake = noHookSinceWake(sp, d.Hooks, *rec.ChannelWrites, d.LastChannelWrite, time.Now())
	}
	return d, true
}

// DirAccessible is whether this process can write to dir and search it (a directory it cannot search cannot take a new entry), by asking the system without writing anything (the hook record
// lives in the same directory, so an unwritable one cannot say so itself). Exported as a var so that a test sets it: a chmod does
// not block a root test.
var DirAccessible = func(dir string) bool { return unix.Access(dir, unix.W_OK|unix.X_OK) == nil }

// writableDir is true when the scan could make dir: the nearest existing path component at or above it is a directory
// this process can write and search. A file in the way, whatever its mode, is not writable.
func writableDir(dir string) bool { return !SpoolFolderUnwritable(dir) }

// SpoolFolderUnwritable is true when this process cannot create or write dir, decided without writing anything: the
// nearest existing path component is not a directory (a file or a dangling link in the way, where mkdir fails though
// access on an ancestor would pass), or it is not writable.
func SpoolFolderUnwritable(dir string) bool {
	for p := dir; ; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil {
			if !fi.IsDir() {
				return true
			}
			return !DirAccessible(p)
		}
		if _, err := os.Lstat(p); err == nil { // a link that points nowhere
			return true
		}
		if filepath.Dir(p) == p {
			return true
		}
	}
}

// ScanSkipOnDisk is, at a shell, the state directory the stored-mail scan skips ("" when it does not): the scan is not
// done (the list has no "scanned" line) and this process cannot write the directory, which is what makes serve skip it.
// It is derived, not read from a record, because the record is kept in the very directory that is not writable.
func ScanSkipOnDisk(sp spool.Spool) string {
	if sp.Dir == "" || readSeqList(filepath.Join(sp.Dir, malformedSeqsFile)).Done || writableDir(sp.Dir) {
		return ""
	}
	return sp.Dir
}

// liveRecord is the record of a serve of this machine that still exists.
func liveRecord(sp spool.Spool) (HookRecord, bool) {
	b, found := sp.HookState()
	if !found {
		return HookRecord{}, false
	}
	var rec HookRecord
	if json.Unmarshal(b, &rec) != nil || rec.PID == "" {
		return HookRecord{}, false
	}
	if host, _ := os.Hostname(); rec.Host != host || holderGone(rec.PID, rec.Start) {
		return HookRecord{}, false
	}
	return rec, true
}
