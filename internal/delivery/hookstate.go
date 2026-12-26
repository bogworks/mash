package delivery

import (
	"encoding/json"
	"os"
	"time"

	"github.com/bogworks/mash/internal/proc"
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
	// Scanning is true while serve checks the stored mail before it delivers any (the core's malformed.go): status at a shell says not ready.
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

// Hookless is how sure serve is that no mash hook runs in this session.
type Hookless int

const (
	HooklessNone      Hookless = iota // a hook has run, or too little is known
	HooklessSuspected                 // HooklessWakes wakes and no hook run
	HooklessProven                    // two tool calls HookGrace apart and no hook run
)

// HookStateOf is the hook state from the spool's own files and the detector's verdict. A hook run since the bind (the
// main session's or its subagent's) wins; then the detector's proven verdict, a refusal since the bind, and the
// suspected verdict, in the order 0.5.5's delivery line used.
func HookStateOf(sp spool.Spool, since time.Time, det Hookless) string {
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

// WakeGrace is how long after a mail wake the lack of a hook run says nothing: a turn needs a moment to start, and
// its first hook a moment more.
const WakeGrace = 30 * time.Second

// NoHookSinceWake is whether a mail wake was written, long enough ago, and no hook has run since: neither the main
// session's nor a subagent's. It says nothing when the hooks are degraded or refused: they are then the known problem.
// The session and a shell both decide with it, so that they agree.
func NoHookSinceWake(sp spool.Spool, hooks string, writes int64, last, now time.Time) bool {
	if hooks == HookDegraded || hooks == HookRefused || writes <= 0 || last.IsZero() || now.Sub(last) < WakeGrace {
		return false
	}
	return !sp.HookedSince(last) && !sp.AliveSince(last)
}

// DiskSession is what a shell knows about the session on this machine, all from one read of its serve's record.
type DiskSession struct {
	Hooks, Storage string
	// MainHook is true when a hook of the main session itself has run since the record's Since (what
	// the core's MainHookRan says in the session).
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
	// NoHookSinceWake is what the core's NoHookSinceWake says in the session.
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
	d := DiskSession{Hooks: HookStateOf(sp, rec.Since, det), Storage: StorageOK, MainHook: sp.HookedSince(rec.Since),
		Scanning: rec.Scanning, Traffic: rec.Traffic, ChannelWrites: rec.ChannelWrites}
	if !sp.Writable() {
		d.Storage = StorageFailing
	}
	if rec.ChannelWrites != nil && rec.LastChannelWrite != nil {
		d.LastChannelWrite = rec.LastChannelWrite.UTC()
		d.NoHookSinceWake = NoHookSinceWake(sp, d.Hooks, *rec.ChannelWrites, d.LastChannelWrite, time.Now())
	}
	return d, true
}

// ScanSkipOnDisk is, at a shell, the state directory the stored-mail scan skips ("" when it does not): the scan is not
// done (the list has no "scanned" line) and this process cannot write the directory, which is what makes serve skip it.
// It is derived, not read from a record, because the record is kept in the very directory that is not writable.
// scanned says whether the list in a state directory has that line: the list is the core's, so the caller passes it in.
func ScanSkipOnDisk(sp spool.Spool, scanned func(dir string) bool) string {
	if sp.Dir == "" || scanned(sp.Dir) || !SpoolFolderUnwritable(sp.Dir) {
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
	if host, _ := os.Hostname(); rec.Host != host || proc.Gone(rec.PID, rec.Start) {
		return HookRecord{}, false
	}
	return rec, true
}
