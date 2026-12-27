package endpoint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
)

// failDropped makes the write of the dropped list fail while the returned flag is set.
func failDropped(t *testing.T) *atomic.Bool {
	t.Helper()
	failing := &atomic.Bool{}
	open := openSeqList
	setVar(t, &openSeqList, func(p string) (*os.File, error) {
		if failing.Load() && filepath.Base(p) == droppedSeqsFile {
			return nil, errors.New("disk full")
		}
		return open(p)
	})
	failing.Store(true)
	return failing
}

// copyOf stores the bytes of the message seq of a's inbox again, as its sender could, and returns the new sequence.
func (g *rig) copyOf(seq uint64) uint64 {
	g.t.Helper()
	ctx := context.Background()
	st, err := g.js.Stream(ctx, taddr("a").InboxStream())
	if err != nil {
		g.t.Fatal(err)
	}
	raw, err := st.GetMsg(ctx, seq)
	if err != nil {
		g.t.Fatal(err)
	}
	cp := nats.NewMsg(raw.Subject)
	cp.Data = raw.Data
	cp.Header.Set(sap.HeaderName, raw.Header.Get(sap.HeaderName))
	js, err := jetstream.New(g.f.e.ConnAs(g.t, g.f.creds["b"], tkey("b")))
	if err != nil {
		g.t.Fatal(err)
	}
	ack, err := js.PublishMsg(ctx, cp)
	if err != nil || ack.Sequence == seq {
		g.t.Fatalf("copy: %+v %v", ack, err)
	}
	return ack.Sequence
}

func droppedList(t *testing.T, g *rig) []uint64 {
	t.Helper()
	dir, err := SpoolDir(g.f.cfgState("a", g.state, false))
	if err != nil {
		t.Fatal(err)
	}
	_, seqs := readRefusedSeqs(filepath.Join(dir, droppedSeqsFile))
	return seqs
}

// A copy whose drop could not be written is not judged: a program that acknowledges it does not make it mail kept.
func TestCopyWithAnUnwrittenDropIsNotShown(t *testing.T) {
	g := newRig(t, 2*time.Second)
	cfg := g.f.cfgState("a", g.state, false)
	failDropped(t)
	ep, ev, stop := serveCfg(t, cfg)
	logged := &lockedLog{}
	ep.log.SetOutput(logged)
	g.send("kept") // #1
	ev.waitFor(t, 1, 10*time.Second)
	waitAckFloor(t, ep, 1)
	g.copyOf(1) // #2
	until(t, "the drop fails", func() bool { return strings.Contains(logged.String(), "#2: dropped duplicate not recorded") })
	stop()
	g.wantUnconfirmed(1)
	if j, ok := readJudgedSince(judgedPath(t, cfg)); !ok || !j.covers(1) || j.covers(2) {
		t.Errorf("judged-since %+v %v: want #1 and not #2", j, ok)
	}
	p := g.hold()
	untilWithin(t, 10*time.Second, "the copy acknowledged", func() bool {
		if g.unconfirmed() == 0 {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if m, err := p.r.Next(ctx); err == nil {
			g.confirm(p, m)
		}
		return false
	}, nil)
	p.r.Stop()
	p.ep.Close()
	g.deprovisionB()
	wantShown(t, cfg, []uint64{1}, []uint64{2})
}

// The write works again: the redelivered copy is judged and listed as dropped, and the record goes on.
func TestCopyIsJudgedWhenItsDropIsWritten(t *testing.T) {
	g := newRig(t, 2*time.Second)
	cfg := g.f.cfgState("a", g.state, false)
	failing := failDropped(t)
	ep, ev, stop := serveCfg(t, cfg)
	logged := &lockedLog{}
	ep.log.SetOutput(logged)
	g.send("kept") // #1
	ev.waitFor(t, 1, 10*time.Second)
	g.copyOf(1) // #2
	until(t, "the drop fails", func() bool { return strings.Contains(logged.String(), "#2: dropped duplicate not recorded") })
	g.send("later") // #3
	ev.waitFor(t, 2, 10*time.Second)
	if j, ok := readJudgedSince(judgedPath(t, cfg)); !ok || j.covers(2) {
		t.Fatalf("judged-since %+v %v: want #2 not covered", j, ok)
	}
	failing.Store(false)
	waitAckFloor(t, ep, 3)
	waitJudged(t, cfg, 3)
	g.send("after") // #4
	waitAckFloor(t, ep, 4)
	waitJudged(t, cfg, 4)
	stop()
	if got := droppedList(t, g); !slices.Equal(got, []uint64{2}) {
		t.Fatalf("dropped %v, want [2]", got)
	}
	if j, _ := readJudgedSince(judgedPath(t, cfg)); !j.covers(2) {
		t.Fatalf("judged-since %+v: want #2 covered", j)
	}
	g.deprovisionB()
	wantShown(t, cfg, []uint64{1, 3, 4}, []uint64{2})
}

// A send with a known id stored past the window is new mail: it is shown and judged.
func TestResendWithAKnownKeyIsJudged(t *testing.T) {
	g := newRig(t, 0)
	cfg := g.f.cfgState("a", g.state, false)
	ctx, cancel := context.WithCancel(context.Background())
	ep, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ep.duplicateWindow = time.Second
	ev := &events{}
	done := make(chan struct{})
	go func() { _ = ep.Run(ctx, ev.deliver); close(done) }()
	defer func() { cancel(); <-done; ep.Close() }()
	g.sendSigned("original", "same-id") // #1
	ev.waitFor(t, 1, 10*time.Second)
	time.Sleep(1500 * time.Millisecond)
	g.sendSigned("re-send", "same-id") // #2
	ev.waitFor(t, 2, 10*time.Second)
	waitAckFloor(t, ep, 2)
	waitJudged(t, cfg, 2)
	g.deprovisionB()
	wantShown(t, cfg, []uint64{1, 2}, nil)
}

// Two copies gathered in one batch with their original are both judged once their drops are written.
func TestTwoCopiesInOneBatch(t *testing.T) {
	g := newRig(t, 0)
	cfg := g.f.cfgState("a", g.state, false)
	g.send("kept") // #1
	g.copyOf(1)    // #2
	g.copyOf(1)    // #3
	cfg.SettleMS = 1000
	ep, ev, stop := serveCfg(t, cfg)
	waitAckFloor(t, ep, 3)
	waitJudged(t, cfg, 3)
	stop()
	if got := ev.all(); len(got) != 1 {
		t.Fatalf("%d events, want 1: %q", len(got), got)
	}
	if got := droppedList(t, g); !slices.Equal(got, []uint64{2, 3}) {
		t.Fatalf("dropped %v, want [2 3]", got)
	}
	g.deprovisionB()
	wantShown(t, cfg, []uint64{1}, []uint64{2, 3})
}
