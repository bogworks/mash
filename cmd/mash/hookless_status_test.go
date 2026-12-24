package main

import (
	"bytes"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/spool"
)

// hooklessWorld starts a session spooled from the start (as the plugin starts it) with no hook ever run, and the
// detector's knobs shortened.
func hooklessWorld(t *testing.T, grace time.Duration) (*world, *session) {
	t.Helper()
	og, ow := endpoint.HookGrace, endpoint.HooklessWakes
	endpoint.HookGrace, endpoint.HooklessWakes = grace, 1
	t.Cleanup(func() { endpoint.HookGrace, endpoint.HooklessWakes = og, ow })
	w := newWorld(t, "a", "b")
	w.env["a"]["MASH_SPOOL_FROM_START"] = "1"
	s := startServe(t, w.env["a"])
	s.initialize(t)
	waitStoredScan(t, w.env["a"])
	return w, s
}

func sendAndWaitSpooled(t *testing.T, w *world, body string) spool.Entry {
	t.Helper()
	sp := spoolFor(w, "a")
	if out, code := w.cli(t, "b", "send", tTo("a"), body); code != 0 {
		t.Fatalf("send: %s", out)
	}
	var e []spool.Entry
	eventually(t, testWait, "serve spooled "+body, func() bool { e, _ = sp.Waiting(); return len(e) == 1 })
	return e[0]
}

// readAcks reports each time the read tool's AfterWrite has finished. Call it before serve starts.
func readAcks(t *testing.T) <-chan struct{} {
	t.Helper()
	c := make(chan struct{}, 16)
	readAckDone = func() { c <- struct{}{} }
	t.Cleanup(func() { readAckDone = nil }) // runs after serve's cleanup, registered later
	return c
}

func waitFor(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(testWait):
		t.Fatal("timed out waiting for " + what)
	}
}

// The read tool acks a held message only once the session is proven hookless; the inbox tool never does.
func TestReadToolAcksOnlyWhenProvenHookless(t *testing.T) {
	acked := readAcks(t)
	w, s := hooklessWorld(t, 150*time.Millisecond)
	sp := spoolFor(w, "a")
	e := sendAndWaitSpooled(t, w, "the body")
	seqArg := `{"number":` + itoa(int(e.Seq)) + `}`
	held := func(what string) {
		t.Helper()
		if ws, _ := sp.Waiting(); len(ws) != 1 || unreadOf(t, w, "a") != 1 {
			t.Fatalf("%s: waiting %d, unread %d, want the message held and unacked", what, len(ws), unreadOf(t, w, "a"))
		}
	}
	// The first tool call of the session: nothing yet shows that no hook runs.
	if out := resultText(s.call(t, 20, "read", seqArg)); !strings.Contains(out, "the body") {
		t.Fatalf("read: %s", out)
	}
	waitFor(t, acked, "the first read's AfterWrite")
	held("first read")
	time.Sleep(endpoint.HookGrace + 100*time.Millisecond)
	// Proven by now, but inbox never acks.
	if out := resultText(s.call(t, 21, "inbox", `{}`)); !strings.Contains(out, "\n"+itoa(int(e.Seq))+" ") || !strings.Contains(out, "the body") {
		t.Fatalf("inbox: %s", out)
	}
	held("inbox")
	if out := resultText(s.call(t, 22, "read", seqArg)); !strings.Contains(out, "the body") {
		t.Fatalf("read: %s", out)
	}
	eventually(t, shownAckBound, "read acked the message", func() bool {
		ws, _ := sp.Waiting()
		return len(ws) == 0 && unreadOf(t, w, "a") == 0
	})
}

// gatedWriter fails every write while down is set: a client that stopped reading. A failed write of the answer to
// request id is reported on failed.
type gatedWriter struct {
	w      io.Writer
	down   atomic.Bool
	id     string
	failed chan struct{}
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	if g.down.Load() {
		if bytes.Contains(p, []byte(g.id)) {
			g.failed <- struct{}{}
		}
		return 0, io.ErrClosedPipe
	}
	return g.w.Write(p)
}

// A read whose result cannot be written to the client leaves the message held: the model never got the body, so
// serve must not ack it. A read that is written drains it.
func TestReadToolDoesNotDrainWhenResultWriteFails(t *testing.T) {
	og, ow := endpoint.HookGrace, endpoint.HooklessWakes
	endpoint.HookGrace, endpoint.HooklessWakes = 150*time.Millisecond, 1
	t.Cleanup(func() { endpoint.HookGrace, endpoint.HooklessWakes = og, ow })
	w := newWorld(t, "a", "b")
	w.env["a"]["MASH_SPOOL_FROM_START"] = "1"
	gw := &gatedWriter{id: `"id":32`, failed: make(chan struct{}, 1)}
	s := startServeOut(t, w.env["a"], func(out io.Writer) io.Writer { gw.w = out; return gw }, "serve")
	s.initialize(t)
	sp := spoolFor(w, "a")
	e := sendAndWaitSpooled(t, w, "the body")
	seqArg := `{"number":` + itoa(int(e.Seq)) + `}`
	s.call(t, 30, "inbox", `{}`)
	time.Sleep(endpoint.HookGrace + 100*time.Millisecond)
	s.call(t, 31, "inbox", `{}`) // the second call, far enough after the first: proven hookless
	gw.down.Store(true)
	s.send(t, `{"jsonrpc":"2.0","id":32,"method":"tools/call","params":{"name":"read","arguments":`+seqArg+`}}`)
	waitFor(t, gw.failed, "the failed write of the read's result") // no AfterWrite follows a failed write
	gw.down.Store(false)
	if ws, _ := sp.Waiting(); len(ws) != 1 || unreadOf(t, w, "a") != 1 {
		t.Fatalf("after a failed write: waiting %d, unread %d, want the message still held and unacked", len(ws), unreadOf(t, w, "a"))
	}
	if out := resultText(s.call(t, 33, "read", seqArg)); !strings.Contains(out, "the body") {
		t.Fatalf("read: %s", out)
	}
	eventually(t, shownAckBound, "a written read acked the message", func() bool {
		ws, _ := sp.Waiting()
		return len(ws) == 0 && unreadOf(t, w, "a") == 0
	})
}

// stallWriter holds the write of the answer to request id for wait: a client slow to read.
type stallWriter struct {
	w    io.Writer
	id   string
	wait time.Duration
}

func (g *stallWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(g.id)) {
		time.Sleep(g.wait)
	}
	return g.w.Write(p)
}

// One read call whose result takes longer than HookGrace to write is still one call: it does not prove the session
// hookless, so the message stays held (ADR 0041). The stall only has to be longer than the grace; a slower machine
// makes it longer still.
func TestOneSlowReadDoesNotAck(t *testing.T) {
	og, ow := endpoint.HookGrace, endpoint.HooklessWakes
	endpoint.HookGrace, endpoint.HooklessWakes = 150*time.Millisecond, 1
	t.Cleanup(func() { endpoint.HookGrace, endpoint.HooklessWakes = og, ow })
	acked := readAcks(t)
	w := newWorld(t, "a", "b")
	w.env["a"]["MASH_SPOOL_FROM_START"] = "1"
	gw := &stallWriter{id: `"id":20`, wait: endpoint.HookGrace + 100*time.Millisecond}
	s := startServeOut(t, w.env["a"], func(out io.Writer) io.Writer { gw.w = out; return gw }, "serve")
	s.initialize(t)
	waitStoredScan(t, w.env["a"])
	sp := spoolFor(w, "a")
	e := sendAndWaitSpooled(t, w, "the body")
	if out := resultText(s.call(t, 20, "read", `{"number":`+itoa(int(e.Seq))+`}`)); !strings.Contains(out, "the body") {
		t.Fatalf("read: %s", out)
	}
	waitFor(t, acked, "the read's AfterWrite")
	if ws, _ := sp.Waiting(); len(ws) != 1 || sp.IsDrained(e.Ref()) {
		t.Fatalf("after one slow read: waiting %d, drained %v, want the message held", len(ws), sp.IsDrained(e.Ref()))
	}
}
