package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/proc"
	"github.com/bogworks/mash/internal/spool"
)

// recorded is a Recorder and its detector with a fake core: a serve whose lease a test takes away.
type recorded struct {
	rec       Recorder
	hl        HooklessDetector
	fault     SpoolFault
	leaseGone atomic.Bool
}

func (e *recorded) HoldsLease() bool                  { return !e.leaseGone.Load() }
func (e *recorded) Scanning() bool                    { return false }
func (e *recorded) TrafficSample() *Traffic           { return nil }
func (e *recorded) Logger() func(string, ...any)      { return nil }
func (e *recorded) CleanupLockWait() time.Duration    { return time.Second }
func (e *recorded) ToolCalled(at time.Time)           { e.hl.ToolCalled(at) }
func (e *recorded) HookState() string                 { return e.hl.HookState() }
func (e *recorded) MainHookRan() bool                 { return e.hl.MainHookRan() }
func (e *recorded) StorageState() string              { return e.hl.StorageState(&e.fault) }
func (e *recorded) NoteSpoolUnbound(err error)        { e.hl.NoteUnbound(err) }
func (e *recorded) RecordHookState()                  { e.recordHookState(context.Background()) }
func (e *recorded) recordHookState(c context.Context) { e.rec.Record(c, &e.hl, e) }
func (e *recorded) clearHookState()                   { e.rec.Clear(&e.hl, e) }
func (e *recorded) NoteChannelWrites(n int64, at time.Time) {
	e.rec.NoteChannelWrites(n, at)
}
func (e *recorded) ChannelWrites() (int64, time.Time) { return e.rec.ChannelWrites() }
func (e *recorded) NoHookSinceWake(n int64, last time.Time) bool {
	return e.hl.NoHookSinceWake(n, last)
}

func boundRecorded(t *testing.T, since time.Time) (*recorded, spool.Spool) {
	t.Helper()
	sp := spool.Spool{Dir: t.TempDir()}
	e := &recorded{}
	e.hl.Bind(sp, since)
	e.hl.FromStart()
	return e, sp
}

// The periodic recorder reads the detector as it stands: one real tool call followed by HookGrace is not two calls.
func TestRecordHookStateSuppliesNoSyntheticCall(t *testing.T) {
	e, sp := boundRecorded(t, time.Now().Add(-time.Minute))
	e.ToolCalled(time.Now().Add(-HookGrace - time.Second))
	e.RecordHookState()
	b, found := sp.HookState()
	if !found {
		t.Fatal("nothing recorded")
	}
	var rec HookRecord
	if err := json.Unmarshal(b, &rec); err != nil || rec.Hooks != "" {
		t.Errorf("one real call recorded as %q (%v)", rec.Hooks, err)
	}
	// two real calls HookGrace apart are proof
	e.ToolCalled(time.Now())
	e.RecordHookState()
	b, _ = sp.HookState()
	_ = json.Unmarshal(b, &rec)
	if rec.Hooks != HookDegraded {
		t.Errorf("two real calls recorded as %q", rec.Hooks)
	}
}

// A serve that stops holding the endpoint takes its own record away, and only its own.
func TestClearHookStateRemovesOnlyItsOwn(t *testing.T) {
	e, sp := boundRecorded(t, time.Now().Add(-time.Minute))
	e.RecordHookState()
	if _, found := sp.HookState(); !found {
		t.Fatal("nothing recorded")
	}
	e.clearHookState()
	if _, found := sp.HookState(); found {
		t.Error("the record outlived the serve's hold")
	}
	// a newer serve's record is left alone
	newer := HookRecord{Since: time.Now(), PID: "1", Host: "h"}
	recordTo(t, sp, newer)
	e.clearHookState()
	if _, found := sp.HookState(); !found {
		t.Error("another serve's record was removed")
	}
}

// A record call that comes after serve's shutdown clear, on the cancelled context of the Run, does not write the record
// back: the lock can be taken on a cancelled context when it is free (#1872).
func TestRecordHookStateAfterClearWritesNothing(t *testing.T) {
	e, sp := boundRecorded(t, time.Now().Add(-time.Minute))
	e.RecordHookState()
	if _, found := sp.HookState(); !found {
		t.Fatal("nothing recorded")
	}
	e.clearHookState()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.recordHookState(ctx)
	if b, found := sp.HookState(); found {
		t.Errorf("the record was written back after the clear: %s", b)
	}
}

// During a handoff the serve that lost the lease must not overwrite the record of the one that took over, forgets what it
// wrote, and rewrites when it holds the lease again.
func TestRecordHookStateOnlyWhileHoldingTheLease(t *testing.T) {
	a, sp := boundRecorded(t, time.Now().Add(-time.Minute))
	a.RecordHookState()
	if _, found := sp.HookState(); !found {
		t.Fatal("A recorded nothing")
	}
	// B (another live process: the parent) takes over and records.
	ppid := os.Getppid()
	host, _ := os.Hostname()
	b := HookRecord{Hooks: HookSuspected, Since: time.Now(), Host: host, PID: strconv.Itoa(ppid)}
	b.Start, _ = proc.Start(ppid)
	recordTo(t, sp, b)
	want, _ := sp.HookState()
	// A's lease is lost: it must not write, and drops its cache.
	a.leaseGone.Store(true)
	a.RecordHookState()
	if got, _ := sp.HookState(); string(got) != string(want) {
		t.Errorf("A overwrote B's record:\n%s\n%s", got, want)
	}
	if a.rec.recorded.Load() != nil {
		t.Error("A kept its cache after losing the lease")
	}
	// A regains the lease: it rewrites, though its detector state is unchanged.
	a.leaseGone.Store(false)
	a.RecordHookState()
	got, _ := sp.HookState()
	var rec HookRecord
	if err := json.Unmarshal(got, &rec); err != nil || rec.PID != strconv.Itoa(os.Getpid()) {
		t.Errorf("A did not rewrite after regaining: %s", got)
	}
	// A foreign record that appears while A holds a cache is not hidden by it.
	recordTo(t, sp, b)
	a.RecordHookState()
	got, _ = sp.HookState()
	if err := json.Unmarshal(got, &rec); err != nil || rec.PID != strconv.Itoa(os.Getpid()) {
		t.Errorf("a stale cache suppressed the rewrite: %s", got)
	}
}

// The state shown (HookState) and the state recorded come from the detector read the same way.
func TestHookStateAgreesWithTheRecord(t *testing.T) {
	e, sp := boundRecorded(t, time.Now().Add(-time.Minute))
	e.ToolCalled(time.Now().Add(-HookGrace - time.Second))
	if h := e.HookState(); h != HookNotRun {
		t.Errorf("one real call shown as %q", h)
	}
	e.RecordHookState()
	if d, ok := SessionOnDisk(sp); !ok || d.Hooks != e.HookState() {
		t.Errorf("recorded %q, shown %q (%v)", d.Hooks, e.HookState(), ok)
	}
}

// MainHookRan is the main session's own hook: a subagent's alive marker makes HookState say ran, and not this.
func TestMainHookRanIgnoresSubagents(t *testing.T) {
	e, sp := boundRecorded(t, time.Now().Add(-time.Minute))
	if e.MainHookRan() {
		t.Fatal("true before any hook")
	}
	if err := sp.Alive(); err != nil {
		t.Fatal(err)
	}
	if h := e.HookState(); h != HookRan || e.MainHookRan() {
		t.Errorf("subagent only: state %q, main hook %v", h, e.MainHookRan())
	}
	if err := sp.Touch(); err != nil {
		t.Fatal(err)
	}
	if !e.MainHookRan() {
		t.Error("false after a main hook")
	}
	if (&recorded{}).MainHookRan() {
		t.Error("true before the spool is bound")
	}
}

// A spool serve could not bind leaves no folder to try, yet storage is failing: mail cannot be stored. A later bind ends it.
func TestStorageFailsWhileSpoolUnbound(t *testing.T) {
	e := &recorded{}
	if got := e.StorageState(); got != StorageOK {
		t.Fatalf("before any try: %s", got)
	}
	e.NoteSpoolUnbound(errors.New("cannot create the state folder"))
	if got := e.StorageState(); got != StorageFailing {
		t.Fatalf("after NoteSpoolUnbound: %s, want %s", got, StorageFailing)
	}
	e.hl.Bind(spool.Spool{Dir: t.TempDir()}, time.Now())
	if got := e.StorageState(); got != StorageOK {
		t.Fatalf("after a bind: %s, want %s", got, StorageOK)
	}
}

// serve records the mail wakes it wrote, and a shell reads them: none yet, then the count and the last time.
func TestRecordHookStateCarriesChannelWrites(t *testing.T) {
	e, sp := boundRecorded(t, time.Now().Add(-time.Minute))
	e.RecordHookState()
	if n, last, ok := channelWritesOnDisk(sp); !ok || n != 0 || !last.IsZero() {
		t.Errorf("none written: %d %v %v", n, last, ok)
	}
	at := time.Now().Add(-time.Second).UTC().Truncate(time.Millisecond)
	e.NoteChannelWrites(3, at)
	e.RecordHookState()
	if n, last, ok := channelWritesOnDisk(sp); !ok || n != 3 || !last.Equal(at) {
		t.Errorf("three written: %d %v %v", n, last, ok)
	}
}

// A record from a serve that did not count channel writes (no channel_writes) says nothing about them; a record with 0 says
// none. A lower count that arrives after a higher one (concurrent notifications run out of order) is ignored.
func TestChannelWritesPresenceAndOrder(t *testing.T) {
	e, sp := boundRecorded(t, time.Now().Add(-time.Minute))
	e.RecordHookState()
	b, _ := sp.HookState()
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil || string(m["channel_writes"]) != "0" {
		t.Fatalf("a record with no writes: %s", b)
	}
	if _, ok := m["last_channel_write"]; ok {
		t.Errorf("last_channel_write with none: %s", b)
	}
	delete(m, "channel_writes")
	old, _ := json.Marshal(m)
	if err := sp.NoteHookState(old); err != nil {
		t.Fatal(err)
	}
	if n, last, ok := channelWritesOnDisk(sp); ok {
		t.Errorf("an old record is known: %d %v", n, last)
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	e.NoteChannelWrites(5, at)
	e.NoteChannelWrites(4, at.Add(-time.Second))
	if n, got := e.ChannelWrites(); n != 5 || !got.Equal(at) {
		t.Errorf("out of order: %d %v", n, got)
	}
}

// channelWritesOnDisk is the channel count and last write a shell reads; ok is false when they are not known.
func channelWritesOnDisk(sp spool.Spool) (int64, time.Time, bool) {
	d, ok := SessionOnDisk(sp)
	if !ok || d.ChannelWrites == nil {
		return 0, time.Time{}, false
	}
	return *d.ChannelWrites, d.LastChannelWrite, true
}

// The session and a shell say the same about a wake with no hook after it.
func TestNoHookSinceWakeInSessionAndOnDisk(t *testing.T) {
	e, sp := boundRecorded(t, time.Now().Add(-time.Hour))
	at := time.Now().Add(-2 * WakeGrace)
	e.NoteChannelWrites(1, at)
	e.RecordHookState()
	if d, ok := SessionOnDisk(sp); !ok || !d.NoHookSinceWake || !e.NoHookSinceWake(1, at) {
		t.Errorf("no hook: disk %v %v, session %v", d.NoHookSinceWake, ok, e.NoHookSinceWake(1, at))
	}
	if err := sp.Touch(); err != nil {
		t.Fatal(err)
	}
	if d, ok := SessionOnDisk(sp); !ok || d.NoHookSinceWake || e.NoHookSinceWake(1, at) {
		t.Errorf("after a hook: disk %v %v, session %v", d.NoHookSinceWake, ok, e.NoHookSinceWake(1, at))
	}
}

// signalled is a recorded that says when the recorder has first asked about the lease.
type signalled struct {
	*recorded
	once  sync.Once
	asked chan struct{}
}

// HoldsLease reads the flag before it signals, so the first answer does not see a loss that follows the signal.
func (s *signalled) HoldsLease() bool {
	held := s.recorded.HoldsLease()
	s.once.Do(func() { close(s.asked) })
	return held
}

// A lease lost while the recorder waits for the spool lock: nothing is written once the lock is free.
func TestRecordHookStateLeaseLostWhileWaitingForTheLock(t *testing.T) {
	e, sp := boundRecorded(t, time.Now().Add(-time.Minute))
	c := &signalled{recorded: e, asked: make(chan struct{})}
	held, err := sp.LockContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	unlock := sync.OnceFunc(held)
	defer unlock()
	done := make(chan struct{})
	go func() { e.rec.Record(context.Background(), &e.hl, c); close(done) }()
	select {
	case <-c.asked: // the lease was held at the first check; the lock is ours until unlock below
	case <-time.After(30 * time.Second):
		t.Fatal("the recorder did not ask about the lease")
	}
	e.leaseGone.Store(true)
	unlock()
	<-done
	if b, found := sp.HookState(); found {
		t.Errorf("written after the lease was lost: %s", b)
	}
}
