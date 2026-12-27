package endpoint

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/spool"
)

// serve's record, at its start, of what the session has been told of refused mail (ADR 0319).

// toldRig is an endpoint bound to an inbox that holds n messages, the state directory of it, and the inbox's identity.
func toldRig(t *testing.T, n int) (e *Endpoint, dir, id string, send func()) {
	t.Helper()
	f := newFixture(t, "a", "b")
	f.state = t.TempDir()
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	send = func() { publishRaw(t, nc, taddr("a").MailSubject(), "", "x") }
	for range n {
		send()
	}
	e = f.client(t, "a")
	id, err := e.bindRefusals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dir, err = SpoolDir(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return e, dir, id, send
}

// clockAhead sets the time serve dates old refusals by.
func clockAhead(t *testing.T, ahead time.Duration, called func()) {
	t.Helper()
	old := LostClock
	t.Cleanup(func() { LostClock = old })
	LostClock = func() time.Time {
		if called != nil {
			called()
		}
		return time.Now().Add(ahead)
	}
}

func refuseNamed(t *testing.T, e *Endpoint, seq uint64) {
	t.Helper()
	claimed := tdot("b")
	if _, added, nameErr, err := e.recordRefusalNamed(seq, &claimed); !added || nameErr != nil || err != nil {
		t.Fatalf("record %d: added=%v name=%v err=%v", seq, added, nameErr, err)
	}
}

// A hook that records a notice while serve is still looking at the old refusals keeps its record: serve commits under
// the spool lock the hook holds, and reads the record again there.
func TestMarkOldRefusalsKeepsWhatAHookWroteMeanwhile(t *testing.T) {
	e, dir, id, _ := toldRig(t, 1)
	refuseNamed(t, e, 1)
	looked := make(chan struct{}, 1)
	clockAhead(t, 0, func() { looked <- struct{}{} })
	unlock, err := spool.Spool{Dir: dir}.Lock() // the hook's run
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { e.markOldRefusalsTold(context.Background()); close(done) }()
	<-looked
	select {
	case <-done:
		t.Error("serve did not wait for the hook's lock")
	case <-time.After(500 * time.Millisecond):
	}
	p := filepath.Join(dir, refusedToldFile)
	want := id + " 1 " + strconv.FormatInt(time.Now().Unix(), 10) + "\n"
	writeFileT(t, p, []byte(want))
	unlock()
	<-done
	if got := readText(t, p); got != want {
		t.Fatalf("told record %q, want the hook's %q", got, want)
	}
}

// With nothing refused yet serve records so, and a refusal whose name could not be written is still told.
func TestRefusalWithoutANameRecordIsToldAfterAStartWithNone(t *testing.T) {
	for _, stored := range []int{0, 1} {
		e, _, _, _ := toldRig(t, stored)
		e.markOldRefusalsTold(context.Background())
		// no senders file, as when its first write failed
		if _, err := e.recordRefusal(1); err != nil {
			t.Fatal(err)
		}
		if r, ok := UntoldRefusals(e.cfg, time.Now()); !ok || r.Count != 1 || len(r.Names) != 0 {
			t.Fatalf("%d stored: %+v %v: want the one refusal told, with no name", stored, r, ok)
		}
	}
}

// A refused list that was lost is rebuilt by the redeliveries, which come after serve has started: a refusal older than
// RecentRefused is not announced as new, whether or not the record of what was told was lost with it.
func TestOldRefusalRebuiltAfterALostListIsNotNew(t *testing.T) {
	e, dir, id, _ := toldRig(t, 3)
	p := filepath.Join(dir, refusedSeqsFile)
	writeFileT(t, p, []byte(refusedSeqsHeader+id+"\n")) // what a start makes of a lost list
	clockAhead(t, 8*24*time.Hour, nil)
	e.markOldRefusalsTold(context.Background())
	refuseNamed(t, e, 3)
	if r, ok := UntoldRefusals(e.cfg, time.Now()); ok {
		t.Fatalf("an old refusal is announced: %+v", r)
	}
}

// With messages on both sides of RecentRefused, what is taken as told ends at the last old one.
func TestStartTakesOnlyOldMailAsTold(t *testing.T) {
	e, dir, id, send := toldRig(t, 2)
	time.Sleep(1100 * time.Millisecond)
	s, err := e.js.Stream(context.Background(), e.ident.InboxStream())
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.storedTime(s)(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	send()
	e.refusedStream.Store(nil)
	e.bindInfo.Store(nil)
	if _, err := e.bindRefusals(context.Background()); err != nil {
		t.Fatal(err)
	}
	old := LostClock
	t.Cleanup(func() { LostClock = old })
	LostClock = func() time.Time { return second.Add(RecentRefused + 500*time.Millisecond) }
	e.markOldRefusalsTold(context.Background())
	if got, want := readText(t, filepath.Join(dir, refusedToldFile)), id+" 2 0\n"; got != want {
		t.Fatalf("told record %q, want %q", got, want)
	}
}

// Who a message says it is from is written before the refusal is listed, so a list that cannot be written leaves the
// name and no hook sees the refusal without it; a list deleted while serve runs is made anew with the name.
func TestClaimedSenderIsWrittenBeforeTheRefusalIsListed(t *testing.T) {
	e, dir, id, _ := toldRig(t, 1)
	p := filepath.Join(dir, refusedSeqsFile)
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	claimed := tdot("b")
	if _, _, _, err := e.recordRefusalNamed(1, &claimed); err == nil {
		t.Fatal("the list was written over a directory")
	}
	sp := filepath.Join(dir, refusedSendersFile)
	want := refusedSeqsHeader + id + "\n1 " + tdot("b") + "\n"
	if got := readText(t, sp); got != want {
		t.Fatalf("senders %q, want %q", got, want)
	}
	// the list and the names are gone while serve runs
	if err := os.Rename(p, p+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(sp, sp+".aside"); err != nil {
		t.Fatal(err)
	}
	refuseNamed(t, e, 1)
	if got := readText(t, sp); got != want {
		t.Fatalf("after a lost list: senders %q, want %q", got, want)
	}
}

// Listed refusals that have all expired out of the inbox stream are taken as told: an upgrade says nothing of them,
// whether newer mail is stored or the stream is empty.
func TestStartTakesExpiredRefusalsAsTold(t *testing.T) {
	for _, newer := range []bool{false, true} {
		e, _, _, send := toldRig(t, 2)
		refuseNamed(t, e, 1)
		refuseNamed(t, e, 2)
		if newer {
			send()
		}
		s, err := e.js.Stream(context.Background(), e.ident.InboxStream())
		if err != nil {
			t.Fatal(err)
		}
		info := *e.bindInfo.Load()
		info.State = s.CachedInfo().State
		// What expiry leaves: the two refused messages are gone, and FirstSeq is past them.
		info.State.FirstSeq = 3
		if !newer {
			info.State.Msgs, info.State.LastSeq = 0, 2
		}
		e.bindInfo.Store(&info)
		e.markOldRefusalsTold(context.Background())
		if r, ok := UntoldRefusals(e.cfg, time.Now()); ok {
			t.Fatalf("newer mail %v: expired refusals are announced: %+v", newer, r)
		}
	}
}
