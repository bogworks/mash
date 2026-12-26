package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/spool"
)

func recordTo(t *testing.T, sp spool.Spool, rec HookRecord) {
	t.Helper()
	b, _ := json.Marshal(rec)
	if err := sp.NoteHookState(b); err != nil {
		t.Fatal(err)
	}
}

// readOnly makes dir refuse new files for the rest of the test, and says false when the test runs where that is not
// possible (as root, whom a mode does not stop).
func readOnly(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	return !(spool.Spool{Dir: dir}).Writable()
}

// A shell reads the session from the record only while the serve that wrote it exists, on this machine; a hook run and a
// refusal are read from the spool itself, and the storage by trying the folder.
func TestSessionOnDisk(t *testing.T) {
	sp := spool.Spool{Dir: t.TempDir()}
	host, _ := os.Hostname()
	since := time.Now().Add(-time.Minute)
	if _, ok := SessionOnDisk(sp); ok {
		t.Fatal("a session with no record")
	}
	self := HookRecord{Hooks: HookSuspected, Since: since, Host: host, PID: strconv.Itoa(os.Getpid())}
	self.Start, _ = procStart(os.Getpid())
	recordTo(t, sp, self)
	if d, ok := SessionOnDisk(sp); !ok || d.Hooks != HookSuspected || d.Storage != StorageOK {
		t.Errorf("suspected: %q %q %v", d.Hooks, d.Storage, ok)
	}
	self.Hooks = ""
	recordTo(t, sp, self)
	if d, ok := SessionOnDisk(sp); !ok || d.Hooks != HookNotRun {
		t.Errorf("not run: %q %v", d.Hooks, ok)
	}
	self.Hooks = HookDegraded
	recordTo(t, sp, self)
	if d, _ := SessionOnDisk(sp); d.Hooks != HookDegraded {
		t.Errorf("degraded: %q", d.Hooks)
	}
	if err := sp.NoteRefused(spool.Refusal{Time: time.Now(), Why: "x"}); err != nil {
		t.Fatal(err)
	}
	if d, _ := SessionOnDisk(sp); d.Hooks != HookDegraded {
		t.Errorf("degraded outranks a refusal: %q", d.Hooks)
	}
	self.Hooks = ""
	recordTo(t, sp, self)
	if d, _ := SessionOnDisk(sp); d.Hooks != HookRefused {
		t.Errorf("refused: %q", d.Hooks)
	}
	if d, _ := SessionOnDisk(sp); d.MainHook {
		t.Error("main hook with no hook run")
	}
	if err := sp.Touch(); err != nil {
		t.Fatal(err)
	}
	if d, _ := SessionOnDisk(sp); d.Hooks != HookRan || !d.MainHook {
		t.Errorf("ran: %q, main hook %v", d.Hooks, d.MainHook)
	}
	other := self
	other.Host = host + "-elsewhere"
	recordTo(t, sp, other)
	if _, ok := SessionOnDisk(sp); ok {
		t.Error("a record of another machine")
	}
	gone := self
	gone.PID = "2147483646" // no such process
	gone.Start = ""
	recordTo(t, sp, gone)
	if _, ok := SessionOnDisk(sp); ok {
		t.Error("a record of a serve that is gone")
	}
	// Own starts the next holder clean
	if err := sp.Own(`{"pid":1}`); err != nil {
		t.Fatal(err)
	}
	if _, found := sp.HookState(); found {
		t.Error("the record outlived Own")
	}
}

// The storage is the reader's own try at the folder; the record says nothing about it.
func TestSessionOnDiskStorageIsTriedByTheReader(t *testing.T) {
	dir := t.TempDir()
	sp := spool.Spool{Dir: dir}
	host, _ := os.Hostname()
	self := HookRecord{Since: time.Now().Add(-time.Minute), Host: host, PID: strconv.Itoa(os.Getpid())}
	self.Start, _ = procStart(os.Getpid())
	recordTo(t, sp, self)
	if b, _ := sp.HookState(); strings.Contains(string(b), "storage") {
		t.Errorf("the record holds a storage field: %s", b)
	}
	if !readOnly(t, dir) {
		t.Skip("a read-only folder is still writable here")
	}
	if d, ok := SessionOnDisk(sp); !ok || d.Storage != StorageFailing {
		t.Errorf("read-only folder: %q %v", d.Storage, ok)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("the try left files behind: %v", entries)
	}
}

func boundEndpoint(t *testing.T, since time.Time) (*Endpoint, spool.Spool) {
	t.Helper()
	sp := spool.Spool{Dir: t.TempDir()}
	e := &Endpoint{}
	e.delivery.hl.bind(sp, since)
	e.delivery.hl.fromStart()
	return e, sp
}

// The periodic recorder reads the detector as it stands: one real tool call followed by HookGrace is not two calls.
func TestRecordHookStateSuppliesNoSyntheticCall(t *testing.T) {
	e, sp := boundEndpoint(t, time.Now().Add(-time.Minute))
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
	e, sp := boundEndpoint(t, time.Now().Add(-time.Minute))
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
	e, sp := boundEndpoint(t, time.Now().Add(-time.Minute))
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
	a, sp := boundEndpoint(t, time.Now().Add(-time.Minute))
	a.RecordHookState()
	if _, found := sp.HookState(); !found {
		t.Fatal("A recorded nothing")
	}
	// B (another live process: the parent) takes over and records.
	ppid := os.Getppid()
	host, _ := os.Hostname()
	b := HookRecord{Hooks: HookSuspected, Since: time.Now(), Host: host, PID: strconv.Itoa(ppid)}
	b.Start, _ = procStart(ppid)
	recordTo(t, sp, b)
	want, _ := sp.HookState()
	// A's lease is lost: it must not write, and drops its cache.
	a.leaseGone.Store(true)
	a.RecordHookState()
	if got, _ := sp.HookState(); string(got) != string(want) {
		t.Errorf("A overwrote B's record:\n%s\n%s", got, want)
	}
	if a.delivery.hookRecorded.Load() != nil {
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
	e, sp := boundEndpoint(t, time.Now().Add(-time.Minute))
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
	e, sp := boundEndpoint(t, time.Now().Add(-time.Minute))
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
	if (&Endpoint{}).MainHookRan() {
		t.Error("true before the spool is bound")
	}
}

// A spool serve could not bind leaves no folder to try, yet storage is failing: mail cannot be stored. A later bind ends it.
func TestStorageFailsWhileSpoolUnbound(t *testing.T) {
	e := &Endpoint{}
	if got := e.StorageState(); got != StorageOK {
		t.Fatalf("before any try: %s", got)
	}
	e.NoteSpoolUnbound(errors.New("cannot create the state folder"))
	if got := e.StorageState(); got != StorageFailing {
		t.Fatalf("after NoteSpoolUnbound: %s, want %s", got, StorageFailing)
	}
	e.delivery.hl.bind(spool.Spool{Dir: t.TempDir()}, time.Now())
	if got := e.StorageState(); got != StorageOK {
		t.Fatalf("after a bind: %s, want %s", got, StorageOK)
	}
}

// serve records the mail wakes it wrote, and a shell reads them: none yet, then the count and the last time.
func TestRecordHookStateCarriesChannelWrites(t *testing.T) {
	e, sp := boundEndpoint(t, time.Now().Add(-time.Minute))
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
	e, sp := boundEndpoint(t, time.Now().Add(-time.Minute))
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

// No hook since the last wake is said only after WakeGrace, with a wake, and with hooks that are not the known problem;
// a hook of the main session or of a subagent at or after the wake ends it.
func TestNoHookSinceWake(t *testing.T) {
	now := time.Now()
	wake := now.Add(-2 * WakeGrace)
	sp := spool.Spool{Dir: t.TempDir()}
	for _, c := range []struct {
		name   string
		hooks  string
		writes int64
		last   time.Time
		want   bool
	}{
		{"not run", HookNotRun, 1, wake, true},
		{"ran before", HookRan, 2, wake, true},
		{"suspected", HookSuspected, 1, wake, true},
		{"degraded", HookDegraded, 1, wake, false},
		{"refused", HookRefused, 1, wake, false},
		{"no wakes", HookRan, 0, time.Time{}, false},
		// the grace is 30 seconds: written out, so that a change of WakeGrace shows here
		{"within the grace", HookRan, 1, now.Add(-30*time.Second + time.Nanosecond), false},
		{"at the grace", HookRan, 1, now.Add(-30 * time.Second), true},
	} {
		if got := noHookSinceWake(sp, c.hooks, c.writes, c.last, now); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	for file, run := range map[string]func(spool.Spool) error{".hooked": spool.Spool.Touch, ".alive": spool.Spool.Alive} {
		sp.Dir = t.TempDir()
		if err := run(sp); err != nil {
			t.Fatal(err)
		}
		set := func(at time.Time) {
			if err := os.Chtimes(filepath.Join(sp.Dir, file), at, at); err != nil {
				t.Fatal(err)
			}
		}
		set(wake.Add(-time.Second))
		if !noHookSinceWake(sp, HookRan, 1, wake, now) {
			t.Errorf("%s before the wake: not said", file)
		}
		set(wake.Add(time.Second))
		if noHookSinceWake(sp, HookRan, 1, wake, now) {
			t.Errorf("%s after the wake: said", file)
		}
	}
}

// The session and a shell say the same about a wake with no hook after it.
func TestNoHookSinceWakeInSessionAndOnDisk(t *testing.T) {
	e, sp := boundEndpoint(t, time.Now().Add(-time.Hour))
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
