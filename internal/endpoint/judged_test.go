package endpoint

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

func judgedPath(t testing.TB, cfg config.Config) string {
	t.Helper()
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, judgedSinceFile)
}

func readFileT(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeFileT(t testing.TB, p string, b []byte) {
	t.Helper()
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// waitJudged waits until the judged-since file has a second line with <to> at least to.
func waitJudged(t *testing.T, cfg config.Config, to uint64) {
	t.Helper()
	p := judgedPath(t, cfg)
	untilWithin(t, 10*time.Second, "judged-since", func() bool {
		j, ok := readJudgedSince(p)
		return ok && j.two && j.to >= to
	}, nil)
}

// serveFailing runs a serve of a whose every delivery fails, so it judges and acknowledges nothing it keeps.
func serveFailing(t *testing.T, cfg config.Config, upTo uint64) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ep, err := Open(ctx, cfg)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = ep.Run(ctx, func(string, map[string]string) error { return errors.New("no") })
		close(done)
	}()
	defer func() { cancel(); <-done; ep.Close() }()
	waitJudged(t, cfg, upTo)
}

// wantShown checks, at a shell, that exactly the messages shown are read and listed and that hidden are refused.
func wantShown(t *testing.T, cfg config.Config, shown, hidden []uint64) {
	t.Helper()
	ctx := context.Background()
	shell, err := OpenClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	for _, seq := range shown {
		if m, err := shell.Read(ctx, seq); err != nil || m.Trust != sap.TrustUnknownSigner {
			t.Errorf("read #%d: %+v %v: want it shown", seq, m, err)
		}
	}
	for _, seq := range hidden {
		var re *RefusedMessageError
		if m, err := shell.Read(ctx, seq); !errors.As(err, &re) {
			t.Errorf("read #%d: %q %v: want a refusal", seq, m.Body, err)
		}
	}
	r, err := shell.ReadInbox(ctx, InboxQuery{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var listed []uint64
	for _, m := range r.Mail {
		listed = append(listed, m.Seq)
	}
	slices.Sort(listed)
	if !slices.Equal(listed, shown) {
		t.Errorf("listed %v, want %v", listed, shown)
	}
}

func (g *rig) deprovisionB() {
	g.t.Helper()
	if err := g.f.adm.Deprovision(context.Background(), taddr("b")); err != nil {
		g.t.Fatal(err)
	}
}

// Mail a program refused is not mail serve kept, before serve starts again and after.
func TestMailAProgramRefusedIsNotShown(t *testing.T) {
	g := newRig(t, 0)
	cfg := g.f.cfgState("a", g.state, false)
	g.send("kept") // #1
	serveStrict(t, g.f, g.state, 1)
	g.f.unknownSignerMsg(t, "a") // #2
	p := g.hold()
	g.wantUnconfirmed(0)
	p.r.Stop()
	p.ep.Close()
	g.deprovisionB()
	wantShown(t, cfg, []uint64{1}, []uint64{2})
	_, _, stop := serveCfg(t, cfg)
	waitJudged(t, cfg, 2)
	stop()
	wantShown(t, cfg, []uint64{1}, []uint64{2})
}

// The same with an older message unacknowledged, which keeps the ack floor below the refused one until serve ends it.
func TestMailAProgramRefusedAboveAnUnackedOne(t *testing.T) {
	g := newRig(t, 2*time.Second)
	cfg := g.f.cfgState("a", g.state, false)
	g.send("kept") // #1
	serveFailing(t, cfg, 1)
	g.f.unknownSignerMsg(t, "a") // #2
	p := g.hold()
	g.wantUnconfirmed(1)
	p.r.Stop()
	p.ep.Close()
	if floor := g.info().AckFloor.Stream; floor >= 2 {
		t.Fatalf("test setup: ack floor %d", floor)
	}
	ep, _, stop := serveCfg(t, cfg)
	waitAckFloor(t, ep, 2)
	stop()
	g.deprovisionB()
	wantShown(t, cfg, []uint64{1}, []uint64{2})
}

// The same at serve's first start on an empty state folder: nobody recorded what was judged before it. #1 was handed
// out before serve started, so it is hidden too: a known limit.
func TestMailAProgramRefusedBeforeTheFirstServe(t *testing.T) {
	g := newRig(t, 2*time.Second)
	cfg := g.f.cfgState("a", g.state, false)
	g.send("kept")               // #1
	g.f.unknownSignerMsg(t, "a") // #2
	p := g.hold()
	g.wantUnconfirmed(1)
	p.r.Stop()
	p.ep.Close()
	if floor := g.info().AckFloor.Stream; floor >= 2 {
		t.Fatalf("test setup: ack floor %d", floor)
	}
	if _, err := os.Stat(judgedPath(t, cfg)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("test setup: judged-since: %v", err)
	}
	ep, _, stop := serveCfg(t, cfg)
	waitAckFloor(t, ep, 2)
	stop()
	g.deprovisionB()
	wantShown(t, cfg, nil, []uint64{1, 2})
}

// v0.6.6's file has one line: it reads as before, and serve adds the second without hiding what was kept.
func TestJudgedSinceOfOneLine(t *testing.T) {
	g := newRig(t, 0)
	cfg := g.f.cfgState("a", g.state, false)
	g.send("kept") // #1
	serveStrict(t, g.f, g.state, 1)
	p := judgedPath(t, cfg)
	line, _, _ := strings.Cut(string(readFileT(t, p)), "\n")
	writeFileT(t, p, []byte(line+"\n"))
	id := line[:strings.LastIndexByte(line, ' ')]
	if j, ok := readJudgedSince(p); !ok || j.two || !j.covers(1) || j.id != id {
		t.Fatalf("one line: %+v %v", j, ok)
	}
	_, _, stop := serveCfg(t, cfg)
	waitJudged(t, cfg, 1)
	stop()
	g.deprovisionB()
	wantShown(t, cfg, []uint64{1}, nil)
}

// v0.6.6 reads the same stream and floor from the file with more lines.
func TestJudgedSinceReadByV066(t *testing.T) {
	old := func(b []byte) (string, uint64, bool) { // v0.6.6's readJudgedSince
		line, _, _ := strings.Cut(string(b), "\n")
		i := strings.LastIndexByte(line, ' ')
		if i <= 0 {
			return "", 0, false
		}
		n, err := strconv.ParseUint(strings.TrimSpace(line[i+1:]), 10, 64)
		if err != nil {
			return "", 0, false
		}
		return line[:i], n, true
	}
	p := filepath.Join(t.TempDir(), judgedSinceFile)
	if err := writeJudgedSince(p, judgedSince{id: "s@t", from: 7, two: true, to: 9, older: [][2]uint64{{1, 3}}}); err != nil {
		t.Fatal(err)
	}
	if id, n, ok := old(readFileT(t, p)); !ok || id != "s@t" || n != 7 {
		t.Fatalf("v0.6.6 reads %q %d %v", id, n, ok)
	}
}

// judgedEndpoint is an endpoint with the file of stream "s" at floor 0, for serve's writes alone.
func judgedEndpoint(t testing.TB) (*Endpoint, string) {
	t.Helper()
	cfg := config.Config{StateDir: t.TempDir(), Owner: "o", Group: "g", Name: "a"}
	p := judgedPath(t, cfg)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, p, []byte("s 0\n"))
	return &Endpoint{cfg: cfg, log: log.New(&strings.Builder{}, "", 0)}, p
}

type undecidedMsg struct {
	jetstream.Msg
	seq uint64
}

func (m undecidedMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: m.seq, Consumer: 1}, NumDelivered: 1}, nil
}
func (undecidedMsg) NakWithDelay(time.Duration) error { return nil }

// A message judge could not decide keeps <to> below it until it is decided.
func TestUndecidedKeepsJudgedBelowIt(t *testing.T) {
	e, p := judgedEndpoint(t)
	e.startJudged("s", 0, 0)
	e.noteJudged(2, true)
	e.leaseGone.Store(true)
	e.judge(context.Background(), undecidedMsg{seq: 3})
	e.noteJudged(4, true)
	if j, _ := readJudgedSince(p); j.to != 2 {
		t.Fatalf("with #3 undecided: %+v, want to 2", j)
	}
	e.noteJudged(3, true)
	if j, _ := readJudgedSince(p); j.to != 4 {
		t.Fatalf("with #3 decided: %+v, want to 4", j)
	}
}

// A serve that did not write what it judged ran in between, or serve was killed between judging and writing: only the
// gap is hidden, and mail not acknowledged is delivered again.
func TestOnlyTheGapIsHidden(t *testing.T) {
	for _, how := range []string{"acknowledged", "not acknowledged"} {
		t.Run(how, func(t *testing.T) {
			g := newRig(t, 2*time.Second)
			cfg := g.f.cfgState("a", g.state, false)
			g.send("kept") // #1
			serveStrict(t, g.f, g.state, 1)
			p := judgedPath(t, cfg)
			before := readFileT(t, p)
			g.send("gap") // #2
			if how == "acknowledged" {
				ep, _, stop := serveCfg(t, cfg)
				waitAckFloor(t, ep, 2)
				stop()
			} else {
				serveFailing(t, cfg, 2)
			}
			writeFileT(t, p, before)
			ep, ev, stop := serveCfg(t, cfg)
			if how == "not acknowledged" {
				ev.waitFor(t, 1, 10*time.Second)
			}
			waitAckFloor(t, ep, 2)
			g.send("after") // #3
			waitAckFloor(t, ep, 3)
			stop()
			g.deprovisionB()
			wantShown(t, cfg, []uint64{1, 3}, []uint64{2})
		})
	}
}

// A write that fails holds no mail up and is logged once.
func TestJudgedWriteFails(t *testing.T) {
	f := newFixture(t, "a", "b")
	cfg := f.cfgState("a", t.TempDir(), false)
	write := writeJudgedSince
	setVar(t, &writeJudgedSince, func(p string, j judgedSince) error {
		if j.to > 0 {
			return errors.New("disk full")
		}
		return write(p, j)
	})
	ctx, cancel := context.WithCancel(context.Background())
	ep, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	logged := &lockedLog{}
	ep.log.SetOutput(logged)
	ev := &events{}
	done := make(chan struct{})
	go func() { _ = ep.Run(ctx, ev.deliver); close(done) }()
	defer func() { cancel(); <-done; ep.Close() }()
	for i, body := range []string{"one", "two"} {
		if _, err := f.client(t, "b").Send(ctx, tdot("a"), body, 0); err != nil {
			t.Fatal(err)
		}
		ev.waitFor(t, i+1, 10*time.Second)
		waitAckFloor(t, ep, uint64(i+1))
	}
	if n := strings.Count(logged.String(), "could not be recorded"); n != 1 {
		t.Fatalf("%d lines about the failed write, want 1:\n%s", n, logged.String())
	}
}

func TestJudgedRanges(t *testing.T) {
	e, p := judgedEndpoint(t)
	for i := range uint64(judgedRangesKeep + 3) { // ranges (10i, 10i+1]
		e.startJudged("s", 10*i, 0)
		e.noteJudged(10*i+1, true)
	}
	j, _ := readJudgedSince(p)
	if len(j.older) != judgedRangesKeep || j.covers(11) || !j.covers(21) || j.covers(22) || !j.covers(10*(judgedRangesKeep+2)+1) {
		t.Fatalf("after %d ranges: %+v", judgedRangesKeep+3, j)
	}

	writeFileT(t, p, []byte("s 4\njudged 9x\njudged 0 2\njudged 3 y\n"))
	j, _ = readJudgedSince(p)
	if !j.two || j.covers(5) || !j.covers(2) || j.covers(4) || len(j.older) != 1 {
		t.Fatalf("damaged lines: %+v", j)
	}
	e.startJudged("s", 8, 0)
	e.noteJudged(9, true)
	if j, _ = readJudgedSince(p); j.covers(8) || !j.covers(9) || !j.covers(2) {
		t.Fatalf("after a damaged second line: %+v", j)
	}
}

// A list that was lost takes the older ranges with it; <to> stays, and from rises to it.
func TestALostListDropsOlderRanges(t *testing.T) {
	for _, lost := range []string{refusedSeqsFile, droppedSeqsFile} {
		t.Run(lost, func(t *testing.T) {
			e, p := judgedEndpoint(t)
			dir := filepath.Dir(p)
			for _, name := range []string{refusedSeqsFile, droppedSeqsFile} {
				if name != lost {
					writeFileT(t, filepath.Join(dir, name), []byte(refusedSeqsHeader+"s\n"))
				}
			}
			writeFileT(t, p, []byte("s 4\njudged 9\njudged 0 2\n"))
			if err := e.markJudging("s", func() uint64 { return 3 }); err != nil {
				t.Fatal(err)
			}
			if j, _ := readJudgedSince(p); len(j.older) != 0 || j.to != 9 || j.from < 9 || j.covers(5) || j.covers(9) || !j.two {
				t.Fatalf("after the loss of %s: %+v", lost, j)
			}
		})
	}
	t.Run("while serving", func(t *testing.T) {
		e, p := judgedEndpoint(t)
		writeFileT(t, p, []byte("s 4\njudged 9\njudged 0 2\n"))
		if err := e.writeFloorLocked(p, "s", 3); err != nil {
			t.Fatal(err)
		}
		if got := string(readFileT(t, p)); got != "s 9\njudged 9\n" {
			t.Fatalf("file %q", got)
		}
	})
}

// lostRecordEndpoint is judgedEndpoint for stream "s" with both lists, as serve starts: it can record refusals.
func lostRecordEndpoint(t *testing.T) (*Endpoint, string) {
	t.Helper()
	e, p := judgedEndpoint(t)
	id := "s"
	e.refusedStream.Store(&id)
	e.bindInfo.Store(&jetstream.StreamInfo{}) // the stream was empty at bind
	if err := e.markJudging(id, func() uint64 { return 0 }); err != nil {
		t.Fatal(err)
	}
	return e, p
}

// refusedByServe records each of seqs as refused and decided, as serve does; #n is the consumer's delivery n.
func refusedByServe(t *testing.T, e *Endpoint, seqs ...uint64) {
	t.Helper()
	for _, seq := range seqs {
		if _, err := e.recordRefusal(seq); err != nil {
			t.Fatal(err)
		}
		judged(e, seq, seq, 1, true)
	}
}

// wantKept checks which of the messages 1 to 6 count as judged and kept, with the ack floor past them.
func wantKept(t *testing.T, e *Endpoint, want ...uint64) {
	t.Helper()
	s := e.refusedSnapshot()
	s.floor = 6
	id := "s"
	var kept []uint64
	for seq := uint64(1); seq <= 6; seq++ {
		if s.judgedAndKept(seq, &id) {
			kept = append(kept, seq)
		}
	}
	if !slices.Equal(kept, want) {
		t.Errorf("judged and kept %v, want %v; judged-since %q", kept, want,
			readFileT(t, judgedPath(t, e.cfg)))
	}
}

// The list is lost while serve runs, and an older message is refused next: what was refused before it, and recorded
// only in the lost list, does not count as judged and kept. Mail kept afterwards does.
func TestRefusedRecordLostWhileServing(t *testing.T) {
	for _, by := range []string{"this serve", "an earlier serve"} {
		t.Run(by, func(t *testing.T) {
			e, p := lostRecordEndpoint(t)
			e.startJudged("s", 0, 0)
			judged(e, 1, 1, 1, false) // #1 keeps <to> at 0
			refusedByServe(t, e, 2, 3, 4, 5)
			n := uint64(5) // the consumer's deliveries so far
			if by == "an earlier serve" {
				n++
				judged(e, 1, n, 2, true) // <to> reaches 5
				e.startJudged("s", 5, n)
			}
			if err := os.Remove(filepath.Join(filepath.Dir(p), refusedSeqsFile)); err != nil {
				t.Fatal(err)
			}
			if _, err := e.recordRefusal(1); err != nil {
				t.Fatal(err)
			}
			judged(e, 1, n+1, 3, true)
			wantKept(t, e)
			judged(e, 6, n+2, 1, true)
			wantKept(t, e, 6)
		})
	}
}

// The same at a start, with the ack floor below the refused mail. A file with one line, v0.6.6's, has no <to>: what
// was delivered before the start is not vouched for either.
func TestRefusedRecordLostBeforeAStart(t *testing.T) {
	for _, file := range []string{"with <to>", "of one line"} {
		t.Run(file, func(t *testing.T) {
			e, p := lostRecordEndpoint(t)
			e.startJudged("s", 0, 0)
			judged(e, 1, 1, 1, true) // kept and not yet acknowledged: the ack floor stays at 0
			refusedByServe(t, e, 2, 3, 4, 5)
			if file == "of one line" {
				writeFileT(t, p, []byte("s 0\n"))
			}
			e.judging = judging{} // serve stops
			for _, name := range []string{refusedSeqsFile, RefusedFile} {
				if err := os.Remove(filepath.Join(filepath.Dir(p), name)); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.markJudging("s", func() uint64 { return 0 }); err != nil {
				t.Fatal(err)
			}
			e.startJudged("s", 5, 5)
			wantKept(t, e)
			judged(e, 6, 6, 1, true)
			wantKept(t, e, 6)
		})
	}
}

// Serve loses the name without seeing it, a program takes it and refuses a message, and serve takes the name back
// without a new start: the refused one is not shown, mail before and after stays shown.
func TestMailRefusedWhileServeWasAway(t *testing.T) {
	setVar(t, &LeaseRefresh, 100*time.Millisecond)
	setVar(t, &LeaseWatchEvery, time.Hour)
	g := newRig(t, 0)
	cfg := g.f.cfgState("a", g.state, false)
	away := cfg
	away.URL = g.line.url()
	ep, _, stop := serveCfg(t, away)
	g.send("before") // #1
	waitJudged(t, cfg, 1)
	waitAckFloor(t, ep, 1)
	g.reconnect(program{ep: ep}, func() {
		g.freeName()
		p := g.take(g.open(g.f.e.URL))
		g.f.unknownSignerMsg(t, "a") // #2
		// Not wantUnconfirmed(0): that can be true before the server counts #2.
		untilWithin(t, 10*time.Second, "#2 acknowledged", func() bool { return g.info().AckFloor.Stream >= 2 }, nil)
		p.r.Stop()
		p.ep.Close()
	})
	kv := putLeaseKV(t, g.f)
	untilWithin(t, 10*time.Second, "the name taken again", func() bool {
		_, err := kv.Get(context.Background(), tkey("a"))
		return err == nil
	}, nil)
	g.send("after") // #3
	waitAckFloor(t, ep, 3)
	stop()
	g.deprovisionB()
	wantShown(t, cfg, []uint64{1, 3}, []uint64{2})
}

// A sender's record that cannot be read keeps <to> below its message.
func TestUnreadSenderKeepsJudgedBelowIt(t *testing.T) {
	shortUnread(t)
	f := newFixture(t, "a", "b")
	cfg := f.cfgState("a", t.TempDir(), false)
	ep, _, _ := serveCfg(t, cfg)
	b := f.client(t, "b")
	failing, reads := failReads(t, tkey("b"))
	forget(ep, tkey("b"), identity(t, f.creds["b"]).User)
	if _, err := b.Send(context.Background(), tdot("a"), "unread", 0); err != nil { // #1
		t.Fatal(err)
	}
	until(t, "the mail is tried", func() bool { return reads.Load() >= 1 })
	f.unknownSignerMsg(t, "a") // #2: refused
	untilWithin(t, 10*time.Second, "#2 refused", func() bool { return RefusedCount(cfg) == 1 }, nil)
	before := reads.Load()
	until(t, "#1 is tried again", func() bool { return reads.Load() > before })
	if j, ok := readJudgedSince(judgedPath(t, cfg)); !ok || j.covers(1) || j.covers(2) {
		t.Fatalf("with #1 unread: %+v %v", j, ok)
	}
	failing.Store(false)
	waitJudged(t, cfg, 2)
}

// A known limit (ADR 0320): a restart while a message is not judged hides mail judged after it, once its sender
// has left the directory.
func TestARestartWithAnUndecidedMessageHidesLaterMail(t *testing.T) {
	shortUnread(t)
	f := newFixture(t, "a", "b", "c")
	cfg := f.cfgState("a", t.TempDir(), false)
	ctx := context.Background()
	b, c := f.client(t, "b"), f.client(t, "c")
	failing, reads := failReads(t, tkey("b"))
	uncovered := func(when string) {
		t.Helper()
		if j, ok := readJudgedSince(judgedPath(t, cfg)); !ok || j.covers(1) || j.covers(2) {
			t.Fatalf("%s: %+v %v: want neither #1 nor #2 covered", when, j, ok)
		}
	}

	ep, ev, stop := serveCfg(t, cfg)
	forget(ep, tkey("b"), identity(t, f.creds["b"]).User)
	if _, err := b.Send(ctx, tdot("a"), "unread", 0); err != nil { // #1
		t.Fatal(err)
	}
	until(t, "the mail is tried", func() bool { return reads.Load() >= 1 })
	if _, err := c.Send(ctx, tdot("a"), "later", 0); err != nil { // #2
		t.Fatal(err)
	}
	ev.waitFor(t, 1, 10*time.Second)
	cons, err := ep.js.Consumer(ctx, ep.ident.InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	until(t, "#2 acknowledged, #1 not", func() bool {
		ci, err := cons.Info(ctx)
		return err == nil && ci.Delivered.Stream == 2 && ci.NumAckPending == 1 && ci.AckFloor.Stream == 0
	})
	uncovered("first serve")
	stop()

	before := reads.Load()
	ep, ev, stop = serveCfg(t, cfg)
	untilWithin(t, 10*time.Second, "#1 is tried again", func() bool { return reads.Load() > before+1 }, nil)
	uncovered("second serve, #1 unread")
	if n := len(ev.all()); n != 0 {
		t.Fatalf("second serve delivered %d with #1 unread", n)
	}
	failing.Store(false)
	ev.waitFor(t, 1, 10*time.Second)
	waitAckFloor(t, ep, 2)
	stop()
	uncovered("#1 judged")

	check := func(trust2 bool) {
		t.Helper()
		shell, err := OpenClient(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer shell.Close()
		if m, err := shell.Read(ctx, 1); err != nil || m.Trust != sap.TrustVerified {
			t.Errorf("read #1: %+v %v: want it verified", m, err)
		}
		want := []uint64{1}
		m, err := shell.Read(ctx, 2)
		var re *RefusedMessageError
		if trust2 {
			want = []uint64{1, 2}
			if err != nil || m.Trust != sap.TrustVerified {
				t.Errorf("read #2: %+v %v: want it shown", m, err)
			}
		} else if !errors.As(err, &re) {
			t.Errorf("read #2: %q %v: want a refusal", m.Body, err)
		}
		r, err := shell.ReadInbox(ctx, InboxQuery{Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		var listed []uint64
		for _, m := range r.Mail {
			listed = append(listed, m.Seq)
		}
		slices.Sort(listed)
		if !slices.Equal(listed, want) {
			t.Errorf("listed %v, want %v", listed, want)
		}
	}
	check(true)
	if err := f.adm.Deprovision(ctx, taddr("c")); err != nil {
		t.Fatal(err)
	}
	check(false)
}

// judged is one delivery, decided or not: stream and consumer sequence, and how often the message was delivered.
func judged(e *Endpoint, seq, consumer, times uint64, decided bool) {
	e.noteDelivered(&jetstream.MsgMetadata{
		Sequence: jetstream.SequencePair{Stream: seq, Consumer: consumer}, NumDelivered: times})
	e.noteJudged(seq, decided)
}

func wantFile(t *testing.T, p, want string) {
	t.Helper()
	if got := string(readFileT(t, p)); got != want {
		t.Fatalf("file %q, want %q", got, want)
	}
}

// A delivery that serve did not see stops <to> until a first delivery above all known numbers.
func TestJudgedGap(t *testing.T) {
	start := func(t *testing.T, delivered, seen uint64) (*Endpoint, string) {
		e, p := judgedEndpoint(t)
		e.startJudged("s", delivered, seen)
		return e, p
	}
	t.Run("ended by a first delivery", func(t *testing.T) {
		e, p := start(t, 0, 0)
		judged(e, 1, 1, 1, true)
		judged(e, 3, 3, 1, true) // consumer 2 went elsewhere
		wantFile(t, p, "s 2\njudged 3\njudged 0 1\n")
		judged(e, 4, 4, 1, true)
		wantFile(t, p, "s 2\njudged 4\njudged 0 1\n")
	})
	t.Run("a redelivery does not end it", func(t *testing.T) {
		e, p := start(t, 0, 0)
		judged(e, 1, 1, 1, true)
		judged(e, 3, 3, 2, true)
		judged(e, 4, 4, 2, true)
		wantFile(t, p, "s 0\njudged 1\n")
		judged(e, 6, 5, 1, true)
		wantFile(t, p, "s 5\njudged 6\njudged 0 1\n")
	})
	t.Run("an undecided first delivery", func(t *testing.T) {
		e, p := start(t, 0, 0)
		judged(e, 1, 1, 1, true)
		judged(e, 3, 3, 1, false)
		wantFile(t, p, "s 0\njudged 1\n")
		judged(e, 3, 4, 2, true)
		wantFile(t, p, "s 0\njudged 1\n")
		judged(e, 4, 5, 1, true)
		wantFile(t, p, "s 3\njudged 4\njudged 0 1\n")
	})
	t.Run("the consumer counts from 1 again", func(t *testing.T) {
		e, p := start(t, 4, 4)
		judged(e, 1, 1, 1, true)
		judged(e, 4, 2, 1, true)
		wantFile(t, p, "s 0\njudged 4\n")
		judged(e, 5, 3, 1, true)
		wantFile(t, p, "s 4\njudged 5\njudged 0 4\n")
	})
	t.Run("a failed write keeps it", func(t *testing.T) {
		e, p := start(t, 0, 0)
		judged(e, 1, 1, 1, true)
		write := writeJudgedSince
		setVar(t, &writeJudgedSince, func(string, judgedSince) error { return errors.New("disk full") })
		judged(e, 3, 3, 1, true)
		writeJudgedSince = write
		judged(e, 3, 4, 2, true)
		wantFile(t, p, "s 0\njudged 1\n")
		judged(e, 4, 5, 1, true)
		wantFile(t, p, "s 3\njudged 4\njudged 0 1\n")
	})
	t.Run("none when serve sees every delivery", func(t *testing.T) {
		e, p := start(t, 0, 7)
		judged(e, 1, 8, 1, true)
		judged(e, 2, 9, 1, false)
		judged(e, 3, 10, 1, true)
		judged(e, 2, 11, 2, true)
		judged(e, 1, 12, 2, true)
		judged(e, 4, 13, 1, true)
		wantFile(t, p, "s 0\njudged 4\n")
	})
	t.Run("at most 32 older ranges", func(t *testing.T) {
		e, p := start(t, 0, 0)
		for i := range uint64(judgedRangesKeep + 3) { // a gap before each of #10, #20, ...
			judged(e, 10*(i+1), 2*(i+1), 1, true)
		}
		j, _ := readJudgedSince(p)
		last := uint64(10 * (judgedRangesKeep + 3))
		if len(j.older) != judgedRangesKeep || j.covers(20) || !j.covers(30) || j.covers(29) || !j.covers(last) {
			t.Fatalf("%+v", j)
		}
	})
}

func BenchmarkNoteJudged(b *testing.B) {
	e, _ := judgedEndpoint(b)
	e.startJudged("s", 0, 0)
	for i := uint64(1); b.Loop(); i++ {
		e.noteJudged(i, true)
	}
}
