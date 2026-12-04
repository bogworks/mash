package endpoint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/sap"
)

// waitAckFloor waits until the inbox consumer of ep's endpoint has acknowledged every message up to seq.
func waitAckFloor(t *testing.T, ep *Endpoint, seq uint64) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ep.inboxAckFloor(context.Background()) >= seq {
			return
		}
	}
	t.Fatalf("ack floor %d after 10s: want at least %d", ep.inboxAckFloor(context.Background()), seq)
}

// serveStrict runs a strict serve of a (accept_unverified off) until it has delivered and acknowledged messages up to
// wantAcked, then stops it. Messages sent after that are stored but never judged.
func serveStrict(t *testing.T, f *fixture, state string, wantAcked uint64) {
	t.Helper()
	ep, ev, stop := serveCfg(t, f.cfgState("a", state, false))
	ev.waitFor(t, 1, 5*time.Second)
	waitAckFloor(t, ep, wantAcked)
	stop()
}

// Mail delivered as verified stays readable and listed after its sender is deleted, labelled unknown-signer; mail
// stored above the ack floor (serve never judged it) stays refused; the counts agree with the list.
func TestMailFromADeletedSenderStaysReadable(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "judged before", 0); err != nil {
		t.Fatal(err)
	}
	serveStrict(t, f, state, 1)
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "never judged", 0); err != nil { // #2: serve is stopped
		t.Fatal(err)
	}
	if err := f.adm.Deprovision(ctx, taddr("b")); err != nil {
		t.Fatal(err)
	}
	shell, err := OpenClient(ctx, f.cfgState("a", state, false))
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()

	m, err := shell.Read(ctx, 1)
	if err != nil || m.Trust != sap.TrustUnknownSigner || string(m.Body) != "judged before" {
		t.Fatalf("read #1: %+v %v", m, err)
	}
	var re *RefusedMessageError
	if _, err := shell.Read(ctx, 2); !errors.As(err, &re) {
		t.Fatalf("read #2 (above the ack floor): %v: want a refusal", err)
	}
	r, err := shell.ReadInbox(ctx, InboxQuery{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Mail) != 1 || r.Mail[0].Seq != 1 || r.Mail[0].Trust != sap.TrustUnknownSigner {
		t.Fatalf("listed: %+v: want only #1, unknown-signer", r.Mail)
	}
	// #2 is dropped (not shown, not recorded as refused), so it is not counted; #1 is shown and not dropped.
	if r.State.Total != 1 || r.State.Waiting != 0 || r.dropped[1] || !r.dropped[2] {
		t.Fatalf("total %d, waiting %d, dropped %v: want 1, 0, only #2", r.State.Total, r.State.Waiting, r.dropped)
	}
}

// Without a refused-sequences file for the stream nobody can say serve judged the message: it stays refused.
func TestMailFromADeletedSenderStaysRefusedWithoutTheSidecar(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "judged before", 0); err != nil {
		t.Fatal(err)
	}
	serveStrict(t, f, state, 1)
	dir, err := SpoolDir(f.cfgState("a", state, false))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, refusedSeqsFile), filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	if err := f.adm.Deprovision(ctx, taddr("b")); err != nil {
		t.Fatal(err)
	}
	shell, err := OpenClient(ctx, f.cfgState("a", state, false))
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	var re *RefusedMessageError
	if _, err := shell.Read(ctx, 1); !errors.As(err, &re) {
		t.Fatalf("read #1 with no sidecar: %v: want a refusal", err)
	}
	r, err := shell.ReadInbox(ctx, InboxQuery{Limit: 20})
	if err != nil || len(r.Mail) != 0 || r.State.Total != 0 {
		t.Fatalf("listed %+v, total %d, %v: want none", r.Mail, r.State.Total, err)
	}
}

// Mail from a signer that was never known, which serve refused, stays refused: it is in the sidecar.
func TestMailFromANeverKnownSignerStaysRefused(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	f.unknownSignerMsg(t, "a") // #1
	cfg := f.cfgState("a", state, false)
	ep, _, stop := serveCfg(t, cfg)
	waitRefused(t, cfg, 1)
	waitAckFloor(t, ep, 1)
	stop()
	shell, err := OpenClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	var re *RefusedMessageError
	if _, err := shell.Read(ctx, 1); !errors.As(err, &re) {
		t.Fatalf("read #1: %v: want a refusal", err)
	}
	r, err := shell.ReadInbox(ctx, InboxQuery{Limit: 20})
	if err != nil || r.Refused != 1 || r.State.Total != 1 {
		t.Fatalf("refused %d, total %d, %v: want 1 refused, still counted", r.Refused, r.State.Total, err)
	}
	for _, m := range r.Mail {
		if len(m.Body) > 0 {
			t.Fatalf("refused body shown: %+v", m)
		}
	}
}

// The refused list was lost and serve restarted: the list is rebuilt empty, so mail acked before the restart is not
// vouched for (it may have been refused by the lost list) and stays refused; mail acked after the restart is shown.
func TestMailAckedBeforeALostRefusedListStaysRefused(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	cfg := f.cfgState("a", state, false)
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "before", 0); err != nil { // #1
		t.Fatal(err)
	}
	serveStrict(t, f, state, 1)
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, refusedSeqsFile), filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	ep, _, stop := serveCfg(t, cfg)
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
		t.Fatalf("read #1 (acked before the list was lost): %v: want a refusal", err)
	}
	m, err := shell.Read(ctx, 2)
	if err != nil || m.Trust != sap.TrustUnknownSigner || string(m.Body) != "after" {
		t.Fatalf("read #2: %+v %v: want it shown, unknown-signer", m, err)
	}
}

// A refused list for this stream with no judged-since file (written by an older serve, which may have lost and rebuilt
// it) gets the current ack floor once a serve starts: mail acked before stays hidden, mail judged after is shown.
func TestMailAckedBeforeAnUpgradeStaysHiddenWithAListButNoJudgedSince(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	cfg := f.cfgState("a", state, false)
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "judged before", 0); err != nil {
		t.Fatal(err)
	}
	serveStrict(t, f, state, 1)
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sp := filepath.Join(dir, judgedSinceFile)
	if err := os.Rename(sp, filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	ep, _, stop := serveCfg(t, cfg)
	waitAckFloor(t, ep, 1)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, _, ok := readJudgedSince(sp); ok {
			break
		}
	}
	if _, _, ok := readJudgedSince(sp); !ok {
		t.Fatal("judged-since not written")
	}
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "after", 0); err != nil { // #2, after the new serve judged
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
	m, err := shell.Read(ctx, 2)
	if err != nil || m.Trust != sap.TrustUnknownSigner || string(m.Body) != "after" {
		t.Fatalf("read #2 after the new serve: %+v %v: want it shown", m, err)
	}
}

// A real refusal is recorded, then the refused list is deleted while the judged-since file still matches the stream:
// the restart rebuilds the list and a new judged-since floor with it, so the refused mail acked before stays refused
// and the count agrees; mail acked after the restart is shown.
func TestMailRefusedAndAckedBeforeARebuiltListStaysRefused(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	cfg := f.cfgState("a", state, false)
	f.unknownSignerMsg(t, "a") // #1
	ep, _, stop := serveCfg(t, cfg)
	waitRefused(t, cfg, 1)
	waitAckFloor(t, ep, 1)
	stop()
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, refusedSeqsFile), filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	ep, _, stop = serveCfg(t, cfg)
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
		t.Fatalf("read #1 (refused, acked, list lost): %v: want a refusal", err)
	}
	m, err := shell.Read(ctx, 2)
	if err != nil || m.Trust != sap.TrustUnknownSigner || string(m.Body) != "after" {
		t.Fatalf("read #2: %+v %v: want it shown, unknown-signer", m, err)
	}
	r, err := shell.ReadInbox(ctx, InboxQuery{Limit: 20})
	if err != nil || len(r.Mail) != 1 || r.Mail[0].Seq != 2 || !r.dropped[1] || RefusedCount(cfg) != 0 {
		t.Fatalf("listed %+v dropped %v count %d %v: want only #2 shown, #1 dropped, count 0 (the rebuilt list is empty)", r.Mail, r.dropped, RefusedCount(cfg), err)
	}
}

// A refused list deleted while serve runs is recreated by the next refusal; the mail refused and acked before it stays
// refused (judged-since is written first, with a floor that covers it).
func TestMailRefusedBeforeAListDeletedWhileServingStaysRefused(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	cfg := f.cfgState("a", t.TempDir(), false)
	f.unknownSignerMsg(t, "a") // #1
	ep, _, stop := serveCfg(t, cfg)
	defer stop()
	waitRefused(t, cfg, 1)
	waitAckFloor(t, ep, 1)
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, refusedSeqsFile), filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	f.unknownSignerMsg(t, "a") // #2: its refusal recreates the list
	waitRefused(t, cfg, 2)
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
	for _, seq := range []uint64{1, 2} {
		if _, err := shell.Read(ctx, seq); !errors.As(err, &re) {
			t.Fatalf("read #%d: %v: want a refusal", seq, err)
		}
	}
}

// A hand-damaged line in the refused list: the readable sequences are still listed, but the list vouches for nothing.
func TestADamagedRefusedListVouchesForNothing(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	cfg := f.cfgState("a", state, false)
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "judged", 0); err != nil { // #1
		t.Fatal(err)
	}
	serveStrict(t, f, state, 1)
	if err := f.adm.Deprovision(ctx, taddr("b")); err != nil {
		t.Fatal(err)
	}
	shell, err := OpenClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	if m, err := shell.Read(ctx, 1); err != nil || m.Trust != sap.TrustUnknownSigner {
		t.Fatalf("read #1 with an intact list: %+v %v: want it shown", m, err)
	}
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	lf, err := os.OpenFile(filepath.Join(dir, refusedSeqsFile), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lf.WriteString("7\n12x4\n"); err != nil {
		t.Fatal(err)
	}
	lf.Close()
	snap := shell.refusedSnapshot()
	id := shell.inboxID.Load()
	if id == nil || !snap.has(7, *id) || !snap.damaged {
		t.Fatalf("snapshot %+v: want #7 listed and the list damaged", snap)
	}
	var re *RefusedMessageError
	if _, err := shell.Read(ctx, 1); !errors.As(err, &re) {
		t.Fatalf("read #1 with a damaged list: %v: want a refusal", err)
	}
}

// InboxAfter (MCP events) lists mail serve judged and kept after its signer is deleted, and not the mail above the floor.
func TestInboxAfterShowsMailJudgedBeforeItsSignerWasDeleted(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	state := t.TempDir()
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "judged before", 0); err != nil {
		t.Fatal(err)
	}
	serveStrict(t, f, state, 1)
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "never judged", 0); err != nil { // #2
		t.Fatal(err)
	}
	if err := f.adm.Deprovision(ctx, taddr("b")); err != nil {
		t.Fatal(err)
	}
	shell, err := OpenClient(ctx, f.cfgState("a", state, false))
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	ms, err := shell.InboxAfter(ctx, 0, 10)
	if err != nil || len(ms) != 1 || ms[0].Seq != 1 || ms[0].Trust != sap.TrustUnknownSigner {
		t.Fatalf("InboxAfter: %+v %v: want only #1, unknown-signer", ms, err)
	}
}
