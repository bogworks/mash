package endpoint

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// failReads fails the reads of the record of name while failing holds, and counts every read of it.
func failReads(t *testing.T, name string) (failing *atomic.Bool, reads *atomic.Int64) {
	t.Helper()
	failing, reads = &atomic.Bool{}, &atomic.Int64{}
	failing.Store(true)
	h := func(key string) error {
		if key != name {
			return nil
		}
		reads.Add(1)
		if failing.Load() {
			return errors.New("no answer")
		}
		return nil
	}
	fetchRecordHook.Store(&h)
	t.Cleanup(func() { fetchRecordHook.Store(nil) })
	return failing, reads
}

// forget drops name from the cached directory, as if it was added after the last load.
func forget(e *Endpoint, name, user string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.dir, name)
	delete(e.dirRev, name)
	delete(e.byUser, user)
}

// shortUnread sets short waits. Call it before anything serves, so that they are restored after that has stopped.
func shortUnread(t *testing.T) {
	setVar(t, &DirectoryPoll, time.Hour)
	setVar(t, &unreadRetryFirst, 100*time.Millisecond)
	setVar(t, &unreadRetryMax, 400*time.Millisecond)
	setVar(t, &unreadLookupFor, 300*time.Millisecond)
}

// Mail of a sender whose record cannot be read is neither refused nor acknowledged, and is delivered as verified once
// the read works.
func TestUnreadSenderRecordIsNoVerdict(t *testing.T) {
	shortUnread(t)
	f := newFixture(t, "a", "b")
	cfg := f.cfgState("a", t.TempDir(), false)
	ep, ev, _ := serveCfg(t, cfg)
	subj := taddr("a").MailSubject()
	bid := identity(t, f.creds["b"])
	failing, reads := failReads(t, tkey("b"))
	forget(ep, tkey("b"), bid.User)
	hdr, _ := bid.Sign(subj, []byte("new sender"), tkey("b"), time.Now(), "")
	publishRaw(t, f.e.ConnAs(t, f.creds["b"], tkey("b")), subj, hdr.Encode(), "new sender")
	state := func() string {
		_, consumer := inboxPulls(ep)
		return fmt.Sprintf("%d reads, serve began reading after %s, events %q, %s%s",
			reads.Load(), ev.began, ev.all(), consumer, ev.ended())
	}
	untilWithin(t, waitBound, "the mail is tried again", func() bool { return reads.Load() >= 3 }, state)
	if n := RefusedCount(cfg); n != 0 {
		t.Fatalf("refused count %d while the record cannot be read, want 0", n)
	}
	cons, err := ep.js.Consumer(context.Background(), ep.ident.InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	if ci, err := cons.Info(context.Background()); err != nil || ci.AckFloor.Stream != 0 {
		t.Fatalf("the message was acknowledged: %+v %v", ci, err)
	}
	if got := ev.all(); len(got) != 0 {
		t.Fatalf("delivered unchecked: %v", got)
	}
	failing.Store(false)
	untilWithin(t, 10*time.Second, "the mail is delivered", func() bool { return len(ev.all()) >= 1 }, state)
	if got := ev.all(); !strings.Contains(got[0], "[verified]") {
		t.Fatalf("event: %s", got[0])
	}
	if n := RefusedCount(cfg); n != 0 {
		t.Fatalf("refused count %d, want 0", n)
	}
}

// The same for a program that receives, which is told of it in one line, not one for every try.
func TestReceiveUnreadSenderRecordIsNoVerdict(t *testing.T) {
	shortUnread(t)
	g := newRig(t, 0)
	p := g.hold()
	failing, reads := failReads(t, tkey("b"))
	forget(p.ep, tkey("b"), identity(t, g.f.creds["b"]).User)
	seq := g.send("new sender")
	g.nothing(p, 2*time.Second)
	if n := reads.Load(); n < 3 {
		t.Fatalf("%d reads, want the mail tried again\nlog:\n%s", n, p.log)
	}
	g.wantUnconfirmed(1)
	if s := p.log.String(); strings.Count(s, "not checked, tried again: ") != 1 || !strings.Contains(s, "no answer") {
		t.Fatalf("want one line with the read's error\nlog:\n%s", s)
	}
	failing.Store(false)
	m := g.next(p, seq)
	if m.Mail.Trust != sap.TrustVerified {
		t.Fatalf("trust %s", m.Mail.Trust)
	}
	g.confirm(p, m)
}

// A record that is absent is a verdict: the mail is refused at its first delivery.
func TestAbsentSenderRecordIsRefusedAtOnce(t *testing.T) {
	shortUnread(t)
	setVar(t, &unreadRetryFirst, time.Hour)
	setVar(t, &unreadRetryMax, time.Hour)
	f := newFixture(t, "a", "b")
	cfg := f.cfgState("a", t.TempDir(), false)
	serveCfg(t, cfg)
	subj := taddr("a").MailSubject()
	xcreds, _ := f.e.Mint(t, taddr("x")) // a valid user, never provisioned
	hdr, _ := identity(t, xcreds).Sign(subj, []byte("unknown"), tkey("x"), time.Now(), "")
	publishRaw(t, f.e.ConnAs(t, f.creds["b"], tkey("b")), subj, hdr.Encode(), "unknown")
	waitRefused(t, cfg, 1)
}

// With accept_unverified on, mail whose sender cannot be read is delivered with its label.
func TestUnreadSenderRecordAcceptUnverified(t *testing.T) {
	shortUnread(t)
	f := newFixture(t, "a", "b")
	ep, ev, _ := serveCfg(t, f.cfgState("a", t.TempDir(), true))
	subj := taddr("a").MailSubject()
	bid := identity(t, f.creds["b"])
	failReads(t, tkey("b"))
	forget(ep, tkey("b"), bid.User)
	hdr, _ := bid.Sign(subj, []byte("new sender"), tkey("b"), time.Now(), "")
	publishRaw(t, f.e.ConnAs(t, f.creds["b"], tkey("b")), subj, hdr.Encode(), "new sender")
	if got := ev.waitFor(t, 1, 10*time.Second); !strings.Contains(got[0], "[unknown-signer]") {
		t.Fatalf("event: %s", got[0])
	}
}

// A failed read, and one that full loads overtook in every round, are remembered briefly; an absent record for a poll
// interval.
func TestUnreadSenderLookupIsRememberedBriefly(t *testing.T) {
	setVar(t, &DirectoryPoll, time.Hour)
	setVar(t, &unreadLookupFor, 500*time.Millisecond)
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	subj := taddr("a").MailSubject()
	bid := identity(t, f.creds["b"])
	failing, reads := failReads(t, tkey("b"))
	forget(a, tkey("b"), bid.User)
	classify := func(id testID, name string) {
		hdr, _ := id.Sign(subj, []byte("body"), name, time.Now(), "")
		a.classify(subj, []string{hdr.Encode()}, []byte("body"), time.Now())
	}
	twice := func(what string, per int64) {
		t.Helper()
		before := reads.Load()
		for range 10 {
			classify(bid, tkey("b"))
		}
		if n := reads.Load() - before; n != per {
			t.Fatalf("%s: %d reads for 10 messages within the time, want %d", what, n, per)
		}
		time.Sleep(600 * time.Millisecond)
		classify(bid, tkey("b"))
		if n := reads.Load() - before; n != 2*per {
			t.Fatalf("%s: %d reads after the time, want %d", what, n, 2*per)
		}
		time.Sleep(600 * time.Millisecond)
	}
	twice("failed read", 1)

	failing.Store(false)
	overtake := func(string) { // a full load is installed during every read
		a.mu.Lock()
		a.fullLoads++
		a.mu.Unlock()
	}
	afterFetchRecordHook.Store(&overtake)
	t.Cleanup(func() { afterFetchRecordHook.Store(nil) })
	twice("overtaken", learnRounds)
	afterFetchRecordHook.Store(nil)

	xcreds, _ := f.e.Mint(t, taddr("x"))
	xid := identity(t, xcreds)
	_, xreads := failReads(t, tkey("x"))
	h := func(string) error { xreads.Add(1); return nil } // the real read: the record is absent
	fetchRecordHook.Store(&h)
	classify(xid, tkey("x"))
	time.Sleep(600 * time.Millisecond)
	classify(xid, tkey("x"))
	if n := xreads.Load(); n != 1 {
		t.Fatalf("absent record: %d reads, want 1 in a poll interval", n)
	}
}

func TestUnreadRetryDelay(t *testing.T) {
	for n, want := range map[uint64]time.Duration{0: time.Second, 1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second,
		5: 16 * time.Second, 6: 30 * time.Second, 1000: 30 * time.Second, math.MaxUint64: 30 * time.Second} {
		if got := unreadRetryDelay(n); got != want {
			t.Errorf("delivery %d: %v, want %v", n, got, want)
		}
	}
}
