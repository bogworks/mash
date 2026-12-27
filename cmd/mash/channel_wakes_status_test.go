package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/spool"
)

var channelWakesRow = regexp.MustCompile(`(?m)^channel wakes sent: (none since this session started|\d+, last \d{4}-\d\d-\d\d \d\d:\d\d UTC)$`)

// shellChannel is channel_writes and last_channel_write of the session object of status --detail --json at the shell
// ("" for a null time). Both fields, and channel_note, must be there.
func shellChannel(t *testing.T, w *world) (int, string) {
	t.Helper()
	out, _ := w.cli(t, "a", "status", "--detail", "--json")
	var m struct {
		Session map[string]json.RawMessage `json:"session"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("status --detail --json: %q: %v", out, err)
	}
	for _, k := range []string{"channel_writes", "last_channel_write", "channel_note"} {
		if _, ok := m.Session[k]; !ok {
			t.Fatalf("no %s in %s", k, out)
		}
	}
	var n *int
	var last *string
	if err := json.Unmarshal(m.Session["channel_writes"], &n); err != nil || n == nil {
		t.Fatalf("channel_writes: %s (%v)", out, err)
	}
	if err := json.Unmarshal(m.Session["last_channel_write"], &last); err != nil {
		t.Fatalf("last_channel_write: %s (%v)", out, err)
	}
	if last == nil {
		return *n, ""
	}
	return *n, *last
}

// Before serve writes a mail wake the tool and the shell say none; after one, both say a count with the time, and
// the usual answer does not mention it.
func TestStatusDetailChannelWritesInSessionAndAtShell(t *testing.T) {
	w, s := hooklessWorld(t, 150*time.Millisecond)
	const none = "channel wakes sent: none since this session started"
	if out := resultText(s.call(t, 40, "status", `{"detail":true}`)); !strings.Contains(out, none) {
		t.Errorf("tool at first: %s", out)
	}
	if out, _ := w.cli(t, "a", "status", "--detail"); !strings.Contains(out, none) {
		t.Errorf("shell at first: %s", out)
	}
	if n, last := shellChannel(t, w); n != 0 || last != "" {
		t.Errorf("shell json at first: %d %q", n, last)
	}
	if _, code := w.cli(t, "b", "send", tTo("a"), "wake me"); code != 0 {
		t.Fatal("send failed")
	}
	s.await(t, testWait, isChannel)
	var tool string
	id := 41
	eventually(t, testWait, "the tool counts the write", func() bool {
		id++
		tool = resultText(s.call(t, id, "status", `{"detail":true}`))
		return !strings.Contains(tool, none)
	})
	if !channelWakesRow.MatchString(tool) || strings.Contains(tool, none) {
		t.Errorf("tool: %s", tool)
	}
	var out string
	eventually(t, testWait, "the shell reads the write from the record", func() bool {
		out, _ = w.cli(t, "a", "status", "--detail")
		return !strings.Contains(out, none)
	})
	if !channelWakesRow.MatchString(out) {
		t.Errorf("shell: %s", out)
	}
	n, last := shellChannel(t, w)
	if _, err := time.Parse(time.RFC3339, last); n < 1 || err != nil || !strings.HasSuffix(last, "Z") {
		t.Errorf("shell json: %d %q (%v)", n, last, err)
	}
	if one, _ := w.cli(t, "a", "status"); strings.Contains(one, "channel") {
		t.Errorf("the usual answer shows it: %q", one)
	}
	if doc, _ := w.cli(t, "a", "doctor"); !regexp.MustCompile(`(?m)^channel +ok +wakes sent: [1-9][0-9]*, last `).MatchString(doc) {
		t.Errorf("doctor: %s", doc)
	}
}

// A wake the shell reads from the record, older than the grace with no hook after it, is named by status --detail and
// doctor at the shell; a hook run ends it. The record's time is set, so nothing waits.
func TestChannelNoteAtShell(t *testing.T) {
	w, s := hooklessWorld(t, time.Hour)
	sp := spoolFor(w, "a")
	var rec map[string]any
	eventually(t, testWait, "serve records its state", func() bool {
		b, ok := sp.HookState()
		rec = nil // Unmarshal keeps a map's old keys
		return ok && json.Unmarshal(b, &rec) == nil && rec["channel_writes"] != nil && rec["scanning"] == nil && rec["traffic"] != nil
	})
	// serve rewrites the record only when what it records changes. Its first traffic sample is such a change and can come
	// after the first record, so the wait above is for a record that has it; the next sample is a minute later.
	rec["channel_writes"], rec["last_channel_write"] = 1, time.Now().Add(-2*delivery.WakeGrace).UTC()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := sp.NoteHookState(b); err != nil {
		t.Fatal(err)
	}
	out, code := w.cli(t, "a", "status", "--detail")
	if code != 0 || !strings.Contains(out, "\n"+strings.Replace(cmds.ChannelNoteNoHook, "; see ", "\nsee ", 1)+"\n") {
		t.Errorf("status: %d %s", code, out)
	}
	if doc, _ := w.cli(t, "a", "doctor"); !regexp.MustCompile(`(?m)^channel +ok +wakes sent: 1, last .*\n +no hook has run since;\n +check the channel flag and the sign-in in /status\n +see "An idle session is not woken" in docs/troubleshooting\.md$`).MatchString(doc) {
		t.Errorf("doctor: %s", doc)
	}
	// the session has written no wake of its own, so its tool says nothing
	if tool := resultText(s.call(t, 40, "status", `{"detail":true}`)); strings.Contains(tool, "no hook has run since") {
		t.Errorf("tool: %s", tool)
	}
	if err := sp.Touch(); err != nil {
		t.Fatal(err)
	}
	if out, _ := w.cli(t, "a", "status", "--detail"); strings.Contains(out, "no hook has run since") {
		t.Errorf("after a hook: %s", out)
	}
}

// Notices are not mail wakes: a serve that waits for a held endpoint and then comes online has sent two, and the tool
// and the shell both still say none. The first mail wake after that counts.
func TestChannelWakesLeaveOutNoticesWhileHeld(t *testing.T) {
	setTiming(t, 50*time.Millisecond, 20*time.Second)
	w := newWorld(t, "a", "b")
	kv := leaseKV(t, w)
	holdLease(t, kv, tAddr("a").Flat())
	s := startServe(t, w.env["a"])
	s.initialize(t)
	s.tools(t)
	s.await(t, testWait, isChannel) // the held notice
	freeLease(t, kv, tAddr("a").Flat())
	s.awaitOnline(t)
	const none = "channel wakes sent: none since this session started"
	if out := resultText(s.call(t, 40, "status", `{"detail":true}`)); !strings.Contains(out, none) {
		t.Errorf("tool after notices: %s", out)
	}
	eventually(t, testWait, "the shell reads no wake", func() bool {
		out, _ := w.cli(t, "a", "status", "--detail")
		return strings.Contains(out, none)
	})
	if _, code := w.cli(t, "b", "send", tTo("a"), "wake me"); code != 0 {
		t.Fatal("send failed")
	}
	s.await(t, testWait, isChannel)
	const one = "channel wakes sent: 1, last "
	id := 41
	eventually(t, testWait, "the tool counts the wake", func() bool {
		id++
		return strings.Contains(resultText(s.call(t, id, "status", `{"detail":true}`)), one)
	})
	eventually(t, testWait, "the shell reads the wake", func() bool {
		out, _ := w.cli(t, "a", "status", "--detail")
		return strings.Contains(out, one)
	})
}

// The count, its time and the no-hook note come from one reading of the wake snapshot: a wake between two readings
// could drop the note while the answer showed the older time.
func TestSessionNowReadsWakesOnce(t *testing.T) {
	reads := 0
	var state atomic.Pointer[sessionState]
	state.Store(&sessionState{ep: asOpened(&endpoint.Endpoint{})})
	src := &statusSource{state: &state, woken: func() (int64, time.Time) {
		reads++
		return 1, time.Now().Add(-time.Hour)
	}}
	src.sessionNow(true)
	if reads != 1 {
		t.Errorf("the wake snapshot was read %d times, want 1", reads)
	}
}

// The session's own tool names a wake older than the grace that no hook has followed, with that wake's count and time,
// and only while the session holds its endpoint; a hook run ends it.
func TestSessionNowHasTheChannelNote(t *testing.T) {
	w := newWorld(t, "a")
	ep := w.openEP(t, "a")
	sp := spool.Spool{Dir: t.TempDir()}
	if err := ep.Delivery().SetSpool(sp, ""); err != nil {
		t.Fatal(err)
	}
	var state atomic.Pointer[sessionState]
	state.Store(&sessionState{ep: asOpened(ep)})
	at := time.Now().Add(-time.Minute)
	src := &statusSource{state: &state, woken: func() (int64, time.Time) { return 2, at }}
	st := src.sessionNow(true)
	if st.ChannelNote == nil || *st.ChannelNote != cmds.ChannelNoteNoHook {
		t.Errorf("channel_note: %v, want %q", st.ChannelNote, cmds.ChannelNoteNoHook)
	}
	if st.ChannelWrites == nil || *st.ChannelWrites != 2 || st.LastChannelWrite == nil || *st.LastChannelWrite != at.UTC().Format(time.RFC3339) {
		t.Errorf("channel_writes %v, last_channel_write %v", st.ChannelWrites, st.LastChannelWrite)
	}
	if st := src.sessionNow(false); st.ChannelNote != nil {
		t.Errorf("without the endpoint: %q", *st.ChannelNote)
	}
	if err := sp.Touch(); err != nil {
		t.Fatal(err)
	}
	if st := src.sessionNow(true); st.ChannelNote != nil {
		t.Errorf("after a hook: %q", *st.ChannelNote)
	}
}
