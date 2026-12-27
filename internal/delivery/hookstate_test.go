package delivery

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/proc"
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
	self.Start, _ = proc.Start(os.Getpid())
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
	self.Start, _ = proc.Start(os.Getpid())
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
		if got := NoHookSinceWake(sp, c.hooks, c.writes, c.last, now); got != c.want {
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
		if !NoHookSinceWake(sp, HookRan, 1, wake, now) {
			t.Errorf("%s before the wake: not said", file)
		}
		set(wake.Add(time.Second))
		if NoHookSinceWake(sp, HookRan, 1, wake, now) {
			t.Errorf("%s after the wake: said", file)
		}
	}
}

// scanOnDisk is whether a shell reads from the serve's record that the stored mail is being checked.
func scanOnDisk(sp spool.Spool) bool {
	d, _ := SessionOnDisk(sp)
	return d.Scanning
}

// A shell reads "checking stored mail" from the serve's record, only while that serve exists.
func TestScanOnDiskReadsTheServesRecord(t *testing.T) {
	sp := spool.Spool{Dir: t.TempDir()}
	if scanOnDisk(sp) {
		t.Fatal("no record, yet scanning")
	}
	host, _ := os.Hostname()
	rec := HookRecord{Since: time.Now(), Host: host, PID: strconv.Itoa(os.Getpid()), Scanning: true}
	rec.Start, _ = proc.Start(os.Getpid())
	recordTo(t, sp, rec)
	if !scanOnDisk(sp) {
		t.Fatal("the record says scanning")
	}
	rec.Scanning = false
	recordTo(t, sp, rec)
	if scanOnDisk(sp) {
		t.Fatal("the record says the scan is over")
	}
	rec.Scanning, rec.PID = true, "999999999"
	recordTo(t, sp, rec)
	if scanOnDisk(sp) {
		t.Fatal("a serve that is gone is not scanning")
	}
}
