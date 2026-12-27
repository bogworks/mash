package endpoint

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/spool"
)

// A signed replay copy at a new sequence, inside the duplicate window, is acked by serve without being shown and is
// recorded in the dropped-duplicate file. After its sender is deleted a shell refuses to read it and does not list it,
// while the original, which serve showed, stays readable.
func TestReplayCopyDroppedByServeIsNotShownAfterTheSignerIsDeleted(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	cfg := f.cfgState("a", state, false)
	ep, ev, stop := serveCfg(t, cfg)
	sent, err := f.client(t, "b").SendDetailed(ctx, tdot("a"), "pay once", SendOptions{ID: "pay-1"})
	if err != nil {
		t.Fatal(err)
	}
	ev.waitFor(t, 1, 10*time.Second)

	admin, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	st, err := admin.Stream(ctx, taddr("a").InboxStream())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := st.GetMsg(ctx, sent.Seq)
	if err != nil {
		t.Fatal(err)
	}
	cp := nats.NewMsg(raw.Subject) // the stored bytes again, with no Nats-Msg-Id: the stream stores it as a new message
	cp.Data = append([]byte(nil), raw.Data...)
	cp.Header.Set(sap.HeaderName, raw.Header.Get(sap.HeaderName))
	attacker, err := jetstream.New(f.e.ConnAs(t, f.creds["b"], tkey("b")))
	if err != nil {
		t.Fatal(err)
	}
	ack, err := attacker.PublishMsg(ctx, cp)
	if err != nil || ack.Duplicate || ack.Sequence == sent.Seq {
		t.Fatalf("copy: %+v %v", ack, err)
	}
	copySeq := ack.Sequence
	waitAckFloor(t, ep, copySeq)
	stop()
	if got := ev.all(); len(got) != 1 {
		t.Fatalf("serve showed %d events, want only the original: %q", len(got), got)
	}
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, dropped := readRefusedSeqs(filepath.Join(dir, droppedSeqsFile))
	if len(dropped) != 1 || dropped[0] != copySeq {
		t.Fatalf("dropped-duplicate lists %v, want only #%d", dropped, copySeq)
	}

	if err := f.adm.Deprovision(ctx, taddr("b")); err != nil {
		t.Fatal(err)
	}
	shell, err := OpenClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	if m, err := shell.Read(ctx, sent.Seq); err != nil || m.Trust != sap.TrustUnknownSigner || string(m.Body) != "pay once" {
		t.Fatalf("read the original: %+v %v: want it shown", m, err)
	}
	var re *RefusedMessageError
	if _, err := shell.Read(ctx, copySeq); !errors.As(err, &re) {
		t.Fatalf("read the copy #%d: %v: want a refusal", copySeq, err)
	}
	r, err := shell.ReadInbox(ctx, InboxQuery{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Mail) != 1 || r.Mail[0].Seq != sent.Seq {
		t.Fatalf("listed: %+v: want only #%d", r.Mail, sent.Seq)
	}
	ms, err := shell.InboxAfter(ctx, 0, 10)
	if err != nil || len(ms) != 1 || ms[0].Seq != sent.Seq {
		t.Fatalf("InboxAfter: %+v %v: want only #%d", ms, err, sent.Seq)
	}
}

// droppedEndpoint is an endpoint with a state directory and a known stream identity, for dedupe with no server.
func droppedEndpoint(t *testing.T, logw *strings.Builder) (e *Endpoint, file string) {
	t.Helper()
	cfg := config.Config{StateDir: t.TempDir(), Owner: "o", Group: "g", Name: "a"}
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e = &Endpoint{cfg: cfg, duplicateWindow: time.Minute, log: log.New(logw, "", 0)}
	id := "stream@test"
	e.refusedStream.Store(&id)
	return e, filepath.Join(dir, droppedSeqsFile)
}

// A redelivery of a sequence already shown is acked and not recorded; a copy at another sequence is recorded before its
// ack, and a copy whose record fails is left unacknowledged.
func TestDedupeRecordsACopyButNotARedelivery(t *testing.T) {
	var logged strings.Builder
	e, file := droppedEndpoint(t, &logged)
	h := &delivery.Held{Msgs: map[spool.Ref]delivery.Pending{}}
	seen := newSeenSet(e.dupWindow())
	now := time.Now()
	first := delivery.Pending{Mail: render.Mail{Seq: 5, At: now}, Msg: &ackCounter{}, Key: "u\x00n"}
	if got := e.dedupe([]delivery.Pending{first}, seen, h); len(got) != 1 {
		t.Fatalf("the original: shown %d", len(got))
	}
	seen.Mark(first)

	redelivered := &ackCounter{}
	if got := e.dedupe([]delivery.Pending{{Mail: render.Mail{Seq: 5, At: now}, Msg: redelivered, Key: "u\x00n"}}, seen, h); len(got) != 0 || redelivered.acks != 1 {
		t.Fatalf("redelivery: shown %d, acks %d, want dropped and acked", len(got), redelivered.acks)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("a redelivery of a shown sequence was recorded as a dropped duplicate")
	}

	cp := &ackCounter{}
	if got := e.dedupe([]delivery.Pending{{Mail: render.Mail{Seq: 6, At: now}, Msg: cp, Key: "u\x00n"}}, seen, h); len(got) != 0 || cp.acks != 1 {
		t.Fatalf("copy: shown %d, acks %d, want dropped and acked", len(got), cp.acks)
	}
	if _, got := readRefusedSeqs(file); len(got) != 1 || got[0] != 6 {
		t.Fatalf("dropped-duplicate lists %v, want [6]", got)
	}

	// A record that cannot be written: the copy stays unacknowledged.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o700); err != nil { // a directory where the file belongs
		t.Fatal(err)
	}
	failed := &ackCounter{}
	if got := e.dedupe([]delivery.Pending{{Mail: render.Mail{Seq: 7, At: now}, Msg: failed, Key: "u\x00n"}}, seen, h); len(got) != 0 || failed.acks != 0 || failed.naks != 0 {
		t.Fatalf("unrecorded copy: shown %d, acks %d, naks %d, want left alone", len(got), failed.acks, failed.naks)
	}
	if !strings.Contains(logged.String(), "#7") {
		t.Fatalf("log %q: want a line for #7", logged.String())
	}
}

// A damaged dropped-duplicate file, or one that is missing or for another stream, makes judgedAndKept vouch for nothing.
func TestADamagedDroppedFileVouchesForNothing(t *testing.T) {
	id := "stream@test"
	snap := func(droppedID string, damaged bool, seqs ...uint64) refusedSnap {
		s := refusedSnap{id: id, seqs: map[uint64]bool{}, floor: 10, since: judgedSince{from: 1}, sinceKnown: true,
			droppedID: droppedID, dropped: map[uint64]bool{}, droppedDamaged: damaged}
		for _, n := range seqs {
			s.dropped[n] = true
		}
		return s
	}
	for _, c := range []struct {
		name string
		s    refusedSnap
		seq  uint64
		want bool
	}{
		{"intact and empty", snap(id, false), 5, true},
		{"listed", snap(id, false, 5), 5, false},
		{"another seq listed", snap(id, false, 6), 5, true},
		{"damaged", snap(id, true), 5, false},
		{"another stream", snap("other@test", false), 5, false},
		{"missing", snap("", false), 5, false},
	} {
		if got := c.s.judgedAndKept(c.seq, &id); got != c.want {
			t.Errorf("%s: judgedAndKept = %v, want %v", c.name, got, c.want)
		}
	}
	// The re-read after the live floor read is checked too.
	lazy := snap(id, false)
	lazy.floor = 0
	lazy.floorFn = func() uint64 { return 10 }
	lazy.refreshFn = func() refusedSnap { return snap(id, false, 5) }
	if lazy.judgedAndKept(5, &id) {
		t.Error("a copy recorded between the snapshot and the floor read was vouched for")
	}
	lazy.refreshFn = func() refusedSnap { return snap(id, false) }
	if !lazy.judgedAndKept(5, &id) {
		t.Error("an intact re-read did not vouch")
	}
}

// A state directory written by an older serve (a refused list and judged-since, no dropped-duplicate file) has the
// floor raised at serve start and the file created, so mail acked before the upgrade stays hidden; mail acked after it
// is shown.
// With no dropped-duplicate file, markJudging raises judged-since to the stream's last sequence, not the ack floor: an
// older serve may have acked copies out of order above the ack floor.
func TestUpgradeFloorIsTheLastStoredSequenceNotTheAckFloor(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir(), Owner: "o", Group: "g", Name: "a"}
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e := &Endpoint{cfg: cfg, log: log.New(&strings.Builder{}, "", 0)}
	id := "stream@test"
	info := &jetstream.StreamInfo{}
	info.State.LastSeq = 7
	e.bindInfo.Store(info)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, refusedSeqsFile), []byte(refusedSeqsHeader+id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.markJudging(id, func() uint64 { return 2 }); err != nil {
		t.Fatal(err)
	}
	if j, ok := readJudgedSince(filepath.Join(dir, judgedSinceFile)); !ok || j.id != id || j.from != 7 {
		t.Fatalf("judged-since %+v ok=%v: want %q 7", j, ok, id)
	}
}

func TestMailAckedBeforeAnUpgradeStaysHiddenWithNoDroppedFile(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	cfg := f.cfgState("a", state, false)
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "acked before", 0); err != nil {
		t.Fatal(err)
	}
	serveStrict(t, f, state, 1)
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dp := filepath.Join(dir, droppedSeqsFile)
	if err := os.Rename(dp, filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	ep, _, stop := serveCfg(t, cfg)
	waitAckFloor(t, ep, 1)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if id, _ := readRefusedSeqs(dp); id != "" {
			break
		}
	}
	if id, _ := readRefusedSeqs(dp); id == "" {
		t.Fatal("dropped-duplicate file not created")
	}
	if j, ok := readJudgedSince(filepath.Join(dir, judgedSinceFile)); !ok || j.from < 1 {
		t.Fatalf("judged-since floor %d ok=%v: want it raised to at least 1", j.from, ok)
	}
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "after", 0); err != nil { // #2
		t.Fatal(err)
	}
	waitAckFloor(t, ep, 2)
	stop()
	if err := f.adm.Deprovision(ctx, taddr("b")); err != nil {
		t.Fatal(err)
	}
	shell, err := OpenClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	var re *RefusedMessageError
	if _, err := shell.Read(ctx, 1); !errors.As(err, &re) {
		t.Fatalf("read #1 acked before the upgrade: %v: want a refusal", err)
	}
	if m, err := shell.Read(ctx, 2); err != nil || m.Trust != sap.TrustUnknownSigner {
		t.Fatalf("read #2: %+v %v: want it shown", m, err)
	}
}
