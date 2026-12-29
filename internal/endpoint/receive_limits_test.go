package endpoint

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
)

func (g *rig) waiting(p program, n int) {
	g.t.Helper()
	untilWithin(g.t, 15*time.Second, "mail waiting", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return len(p.r.waiting) == n
	}, nil)
}

// keepNewest has the mailbox drop all but its n newest mails, as a full one does.
func (g *rig) keepNewest(n int64) {
	g.t.Helper()
	st, err := g.js.Stream(context.Background(), taddr("a").InboxStream())
	if err != nil {
		g.t.Fatal(err)
	}
	cfg := st.CachedInfo().Config
	cfg.MaxMsgs = n
	if _, err := g.js.UpdateStream(context.Background(), cfg); err != nil {
		g.t.Fatal(err)
	}
}

// A renewal behind mail that the program does not take is installed all the same, and not acknowledged.
func TestReceiveCredentialBehindUnreadMail(t *testing.T) {
	setVar(t, &receiveTidy, 200*time.Millisecond)
	g := newRig(t, 0)
	for range pullMessages {
		g.send("mail")
	}
	p := g.hold()
	g.waiting(p, pullMessages) // nothing more is asked for
	tok := g.f.e.Reissue(t, g.f.creds["a"], tdot("a"), credIat(t, g.f.creds["a"])+5)
	g.f.mailCredential(t, "a", tok)
	untilWithin(t, 10*time.Second, "the renewal installed",
		func() bool { return holdsCredential(g.f.creds["a"], tok) }, p.log.String)
	untilWithin(t, 10*time.Second, "read to the end", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return p.r.looked == pullMessages+1 && !p.r.looking
	}, p.log.String)
	if n := strings.Count(p.log.String(), "mash took a new credential"); n != 1 {
		t.Fatalf("reported %d times:\n%s", n, p.log)
	}
	g.wantUnconfirmed(pullMessages + 1)
	for range pullMessages { // the delivery comes now
		if _, err := p.r.Next(ctxFor(t, 10*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	g.wantUnconfirmed(pullMessages)
	if s := p.log.String(); !strings.Contains(s, "found this credential already") {
		t.Fatalf("the delivery:\n%s", s)
	}
}

// limit sets how many mails the server leaves unconfirmed at most.
func (g *rig) limit(n int) {
	g.t.Helper()
	cfg := g.info().Config
	cfg.MaxAckPending = n
	if _, err := g.js.UpdateConsumer(context.Background(), taddr("a").InboxStream(), cfg); err != nil {
		g.t.Fatal(err)
	}
}

// A renewal that the server does not send, as many mails being unconfirmed as it allows, is installed all the same.
func TestReceiveCredentialBehindTheLimit(t *testing.T) {
	setVar(t, &receiveTidy, 200*time.Millisecond)
	g := newRig(t, 0)
	g.limit(3)
	for range 3 {
		g.send("mail")
	}
	p := g.hold()
	g.waiting(p, 3)
	tok := g.f.e.Reissue(t, g.f.creds["a"], tdot("a"), credIat(t, g.f.creds["a"])+5)
	g.f.mailCredential(t, "a", tok)
	untilWithin(t, 10*time.Second, "the renewal installed",
		func() bool { return holdsCredential(g.f.creds["a"], tok) }, p.log.String)
	g.wantUnconfirmed(4)
}

// gets has f told of each sequence that a direct read of the mailbox asks for. The reads are seen on a connection of
// their own, so f hears of one after it is done: caughtUp returns once f was told of all that were done before the call.
func (g *rig) gets(f func(seq uint64)) (caughtUp func()) {
	g.t.Helper()
	tap := g.f.e.Conn(g.t, g.f.e.AdminCreds)
	if _, err := tap.Subscribe("$JS.API.DIRECT.GET."+taddr("a").InboxStream(), func(m *nats.Msg) {
		var ask struct {
			Seq uint64 `json:"seq"`
		}
		if json.Unmarshal(m.Data, &ask) == nil {
			f(ask.Seq)
		}
	}); err != nil {
		g.t.Fatal(err)
	}
	caughtUp = func() {
		g.t.Helper()
		if err := tap.Flush(); err != nil {
			g.t.Fatal(err)
		}
		told := make(chan struct{})
		if err := tap.Barrier(func() { close(told) }); err != nil {
			g.t.Fatal(err)
		}
		select {
		case <-told:
		case <-time.After(30 * time.Second):
			g.t.Fatal("the reads done are not all told of")
		}
	}
	caughtUp()
	return caughtUp
}

// holdNoCreds is hold with a credentials file that is not there, so that a delivery cannot be swapped in. appear puts
// the file there.
func (g *rig) holdNoCreds() (p program, creds string, appear func()) {
	g.t.Helper()
	creds = filepath.Join(g.t.TempDir(), "a.creds")
	p = g.open(g.line.url())
	p.ep.cfg.Creds = creds
	return g.take(p), creds, func() {
		old, err := os.ReadFile(g.f.creds["a"])
		if err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(creds+".new", old, 0o600); err != nil {
			g.t.Fatal(err)
		}
		if err := os.Rename(creds+".new", creds); err != nil {
			g.t.Fatal(err)
		}
	}
}

// A renewal that could not be installed when it came, and that more mail has followed than the pull loop holds, is
// read again by itself and installed. The mail between is not read again.
func TestReceiveCredentialRetriedBehindUnreadMail(t *testing.T) {
	setVar(t, &receiveTidy, 200*time.Millisecond)
	setVar(t, &credentialRetryDelay, time.Minute) // the server does not send it again in this test
	g := newRig(t, 0)
	var first, between atomic.Int32 // reads of the delivery, and of the mail between it and what arrived last
	caughtUp := g.gets(func(seq uint64) {
		switch {
		case seq == 1:
			first.Add(1)
		case seq <= pullMessages:
			between.Add(1)
		}
	})
	tok := g.f.e.Reissue(t, g.f.creds["a"], tdot("a"), credIat(t, g.f.creds["a"])+5)
	p, creds, appear := g.holdNoCreds()
	g.f.mailCredential(t, "a", tok)
	untilWithin(t, 10*time.Second, "the delivery handed back",
		func() bool { return strings.Contains(p.log.String(), "will be retried") }, p.log.String)
	for range pullMessages {
		g.send("mail")
	}
	g.waiting(p, pullMessages-1) // nothing more is asked for
	untilWithin(t, 10*time.Second, "a look to the end", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return p.r.looked == pullMessages+1 && !p.r.looking
	}, p.log.String)
	caughtUp()
	first.Store(0)
	between.Store(0) // each was read to be judged, and by the first look
	untilWithin(t, 10*time.Second, "read again at several ticks",
		func() bool { return first.Load() >= 3 }, p.log.String)
	appear()
	untilWithin(t, 10*time.Second, "the renewal installed",
		func() bool { return holdsCredential(creds, tok) }, p.log.String)
	untilWithin(t, 10*time.Second, "forgotten", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return len(p.r.renewals) == 0 && p.r.looked == pullMessages+1 && !p.r.looking
	}, p.log.String)
	caughtUp()
	if n := between.Load(); n != 0 {
		t.Fatalf("%d reads of the mail between", n)
	}
	g.wantUnconfirmed(pullMessages + 1)
}

// A renewal that only the look finds, and that it cannot install yet, is read again by itself: the mail stored after
// it is not read again.
func TestReceiveCredentialFoundByTheLookRetried(t *testing.T) {
	setVar(t, &receiveTidy, 200*time.Millisecond)
	g := newRig(t, 0)
	const renewal, more = pullMessages + 1, 5
	var reads, after atomic.Int32 // of the delivery, and of the mail after it
	caughtUp := g.gets(func(seq uint64) {
		switch {
		case seq == renewal:
			reads.Add(1)
		case seq > renewal && seq <= renewal+more:
			after.Add(1)
		}
	})
	for range pullMessages {
		g.send("mail")
	}
	tok := g.f.e.Reissue(t, g.f.creds["a"], tdot("a"), credIat(t, g.f.creds["a"])+5)
	p, creds, appear := g.holdNoCreds()
	g.waiting(p, pullMessages) // nothing more is asked for
	g.f.mailCredential(t, "a", tok)
	for range more {
		g.send("after")
	}
	readAgain := func(n int32) {
		t.Helper()
		want := reads.Load() + n
		untilWithin(t, 10*time.Second, "the renewal read again",
			func() bool { return reads.Load() >= want }, p.log.String)
	}
	readAgain(2)
	// The first look may have begun before the last mail was sent: wait for the one that read it.
	untilWithin(t, 10*time.Second, "a look to the end", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return p.r.looked == renewal+more && !p.r.looking
	}, p.log.String)
	caughtUp()
	after.Store(0)
	readAgain(3)
	caughtUp()
	if n := after.Load(); n != 0 {
		t.Fatalf("%d reads of the mail after the renewal", n)
	}
	appear()
	untilWithin(t, 10*time.Second, "the renewal installed",
		func() bool { return holdsCredential(creds, tok) }, p.log.String)
	untilWithin(t, 10*time.Second, "forgotten", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return len(p.r.renewals) == 0 && p.r.looked == renewal+more && !p.r.looking
	}, p.log.String)
	g.wantUnconfirmed(renewal + more)
}

// A renewal that an earlier program gave back with a delay, and that lies below mail delivered since, is installed
// long before the server sends it again.
func TestReceiveCredentialGivenBackEarlier(t *testing.T) {
	setVar(t, &receiveTidy, 200*time.Millisecond)
	g := newRig(t, 0)
	tok := g.f.e.Reissue(t, g.f.creds["a"], tdot("a"), credIat(t, g.f.creds["a"])+5)
	g.f.mailCredential(t, "a", tok)
	cons, err := g.js.Consumer(context.Background(), taddr("a").InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	m, err := cons.Next()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.NakWithDelay(time.Minute); err != nil {
		t.Fatal(err)
	}
	for range pullMessages {
		g.send("newer")
	}
	p := g.hold()
	g.waiting(p, pullMessages) // nothing more is asked for
	untilWithin(t, 10*time.Second, "the renewal installed",
		func() bool { return holdsCredential(g.f.creds["a"], tok) }, p.log.String)
}

// With as many held as the server leaves unconfirmed, Fetch returns none at once, also when the mailbox dropped one of
// them and the server has no room by its own count.
func TestReceiveFetchAtTheLimitAfterADrop(t *testing.T) {
	g := newRig(t, 0)
	g.limit(3)
	for _, body := range []string{"gone", "kept", "delayed"} {
		g.send(body)
	}
	c, err := g.js.Consumer(context.Background(), taddr("a").InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	var sent []jetstream.Msg
	for range 3 {
		m, err := c.Next()
		if err != nil {
			t.Fatal(err)
		}
		sent = append(sent, m)
	}
	// The third keeps one of the server's three places, and is never with the program.
	for i, d := range []time.Duration{300 * time.Millisecond, 300 * time.Millisecond, time.Minute} {
		if err := sent[i].NakWithDelay(d); err != nil {
			t.Fatal(err)
		}
	}
	p := g.hold()
	g.next(p, 1)
	kept := g.next(p, 2)
	for range 3 {
		g.send("more")
	}
	g.keepNewest(5) // #1 is dropped
	g.next(p, 4)    // the third the program holds
	start := time.Now()
	got, err := p.r.Fetch(ctxFor(t, 15*time.Second), 10)
	if d := time.Since(start); err != nil || len(got) != 0 || d > 10*time.Second {
		t.Fatalf("Fetch at the limit: %d mails, %v after %v; want none, at once\nlog:\n%s", len(got), err, d, p.log)
	}
	g.confirm(p, kept)
	got, err = p.r.Fetch(ctxFor(t, 10*time.Second), 1)
	if err != nil || len(got) != 1 || got[0].Mail.Seq != 5 {
		t.Fatalf("Fetch after a confirm: %d mails, %v; want #5\nlog:\n%s", len(got), err, p.log)
	}
}

// Handed-back mail that the mailbox dropped does not fill the consumer for Fetch.
func TestReceiveFetchDroppedHandedBack(t *testing.T) {
	setVar(t, &leaseConfirmFor, time.Hour) // a forced verdict holds as long as the test needs it
	g := newRig(t, 0)
	m := g.refusedAndLate()
	g.limit(1)
	p := g.hold()
	confirmed := func(v leaseVerdict) {
		p.ep.live.mu.Lock()
		defer p.ep.live.mu.Unlock()
		p.ep.live.res, p.ep.live.at = v, time.Now()
	}
	confirmed(verdictUnknown) // the name cannot be confirmed: the refusal hands the mail back
	p.r.arrive(stayNak{m})
	confirmed(0)
	g.keepNewest(1)
	got, err := p.r.Fetch(ctxFor(t, 15*time.Second), 10)
	if err != nil || len(got) != 1 || string(got[0].Mail.Body) != "late" {
		t.Fatalf("Fetch: %d mails, %v; want the one on its way\nlog:\n%s", len(got), err, p.log)
	}
}

// No more is handed out than the server leaves unconfirmed, also after the mailbox dropped an unconfirmed mail.
func TestReceiveNoMoreThanTheLimit(t *testing.T) {
	g := newRig(t, 0)
	cfg := g.info().Config
	cfg.MaxAckPending = 2
	if _, err := g.js.UpdateConsumer(context.Background(), taddr("a").InboxStream(), cfg); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		g.send("mail")
	}
	p := g.hold()
	g.next(p, 1)
	second := g.next(p, 2)
	g.keepNewest(2)
	g.waiting(p, 1) // the server sends another
	g.nothing(p, 500*time.Millisecond)
	if got, err := p.r.Fetch(ctxFor(t, 10*time.Second), 10); err != nil || len(got) != 0 {
		t.Fatalf("Fetch at the limit: %d mails, %v", len(got), err)
	}
	g.confirm(p, second)
	g.next(p, 3)
}

// A mail that the mailbox dropped does not stand for one still on its way.
func TestReceiveFetchDroppedUnconfirmed(t *testing.T) {
	g := newRig(t, 0)
	g.send("gone")
	g.send("late")
	c, err := g.js.Consumer(context.Background(), taddr("a").InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []time.Duration{300 * time.Millisecond, 3 * time.Second} {
		m, err := c.Next()
		if err != nil {
			t.Fatal(err)
		}
		if err := m.NakWithDelay(d); err != nil {
			t.Fatal(err)
		}
	}
	p := g.hold()
	g.next(p, 1)
	g.keepNewest(1)
	got, err := p.r.Fetch(ctxFor(t, 15*time.Second), 10)
	if err != nil || len(got) != 1 || string(got[0].Mail.Body) != "late" {
		t.Fatalf("Fetch: %d mails, %v; want the one on its way", len(got), err)
	}
}

// A refusal that is finished after the receiver has ended is not acknowledged.
func TestReceiveNoRefusalAckAfterTheEnd(t *testing.T) {
	g := newRig(t, 0)
	p := g.open(g.line.url())
	l := &stuckLog{free: make(chan struct{})}
	p.ep.log.SetOutput(l)
	p = g.take(p)
	release := sync.OnceFunc(func() { close(l.free) })
	t.Cleanup(release) // first of the cleanups
	var acks, naks atomic.Int32
	tap := g.f.e.Conn(t, g.f.e.AdminCreds)
	if _, err := tap.Subscribe("$JS.ACK.>", func(m *nats.Msg) {
		switch s := string(m.Data); {
		case s == "" || s == "+ACK":
			acks.Add(1)
		case strings.HasPrefix(s, "-NAK"):
			naks.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := tap.Flush(); err != nil {
		t.Fatal(err)
	}
	l.blocked.Store(true) // the line about the refusal blocks, and its ack comes after it
	publishRaw(t, g.f.e.ConnAs(t, g.f.creds["b"], tkey("b")), taddr("a").MailSubject(), "", "unsigned")
	untilWithin(t, 10*time.Second, "the refusal held", func() bool { return l.stuck.Load() > 0 }, nil)
	p.r.finish(errReceiverStopped)
	release()
	untilWithin(t, 10*time.Second, "an answer to the server", func() bool { return acks.Load()+naks.Load() > 0 }, nil)
	if a := acks.Load(); a != 0 {
		t.Fatalf("%d acknowledgements, want the mail handed back", a)
	}
}

// infoCount counts the questions about the consumer.
type infoCount struct {
	jetstream.Consumer
	n *atomic.Int32
}

func (c infoCount) Info(ctx context.Context) (*jetstream.ConsumerInfo, error) {
	c.n.Add(1)
	return c.Consumer.Info(ctx)
}

// A confirmed mail leaves the list once what was sent before has arrived, also with newer deliveries on their way, and
// without another question to the server.
func TestReceiveDoneLeavesByItself(t *testing.T) {
	setVar(t, &receiveTidy, time.Hour) // the test tidies itself
	setVar(t, &receiveRetry, time.Hour)
	g := newRig(t, 0)
	p := g.hold()
	setTop := func(n uint64) {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		p.r.top = n
	}
	g.confirm(p, g.next(p, g.send("one")))
	first := g.info().Delivered.Consumer
	setTop(first - 1) // the last delivery has not arrived
	p.r.dropDone()
	if n := g.listed(p); n != 1 {
		t.Fatalf("%d on the list while a delivery is on its way", n)
	}
	second := g.next(p, g.send("two"))
	g.confirm(p, second)
	setTop(first) // the one of "one" has arrived, that of "two" has not
	p.r.dropDone()
	p.r.mu.Lock()
	_, kept := p.r.list[second.Mail.Seq]
	n := len(p.r.list)
	p.r.mu.Unlock()
	if n != 1 || !kept {
		t.Fatalf("%d on the list, the newer one among them: %v", n, kept)
	}
	var asked atomic.Int32
	p.r.cons = infoCount{p.r.cons, &asked}
	p.r.dropDone()
	setTop(first + 1)
	p.r.dropDone()
	if n, q := g.listed(p), asked.Load(); n != 0 || q != 0 {
		t.Fatalf("%d on the list after %d questions, want 0 and 0", n, q)
	}
}

// A mail that cannot be checked holds Fetch up for two tries, not longer, and is handed out once it can be.
func TestReceiveFetchPastAnUncheckedMail(t *testing.T) {
	for _, good := range []bool{false, true} {
		t.Run(fmt.Sprintf("good mail %v", good), func(t *testing.T) {
			shortUnread(t)
			setVar(t, &unreadRetryFirst, 500*time.Millisecond) // so that the tries are told apart
			setVar(t, &unreadRetryMax, time.Second)
			g := newRig(t, 0)
			p := g.hold()
			failing, reads := failReads(t, tkey("b"))
			forget(p.ep, tkey("b"), identity(t, g.f.creds["b"]).User)
			seq := g.send("unchecked")
			last, want := seq, 0
			if good { // from a itself, whose record is at hand
				var err error
				if last, err = p.ep.Send(context.Background(), tdot("a"), "good", 0); err != nil {
					t.Fatal(err)
				}
				want = 1
			}
			g.counted(last)
			for i := range 2 { // and again, with the mail aside by then
				start := time.Now()
				got, err := p.r.Fetch(ctxFor(t, 10*time.Second), 10)
				if d := time.Since(start); err != nil || len(got) != want || d > 5*time.Second {
					t.Fatalf("Fetch: %d mails, %v after %v; want %d\nlog:\n%s", len(got), err, d, want, p.log)
				}
				for _, m := range got {
					if string(m.Mail.Body) != "good" {
						t.Fatalf("Fetch gave %q", m.Mail.Body)
					}
					g.confirm(p, m)
				}
				want = 0
				if n := reads.Load(); i == 0 && n > 2 { // one read a try
					t.Fatalf("Fetch waited for %d reads, want two tries at most\nlog:\n%s", n, p.log)
				}
			}
			if s := p.log.String(); !strings.Contains(s, fmt.Sprintf("#%d not checked, tried again: ", seq)) {
				t.Fatalf("the mail is not named\nlog:\n%s", s)
			}
			failing.Store(false)
			m := g.next(p, seq)
			g.confirm(p, m)
			g.nothing(p, time.Second)
			g.wantUnconfirmed(0)
			p.r.mu.Lock()
			defer p.r.mu.Unlock()
			if len(p.r.aside) != 0 || len(p.r.unchecked) != 0 {
				t.Fatalf("aside %v, unchecked %v", p.r.aside, p.r.unchecked)
			}
		})
	}
}

// After one failed try Fetch still waits for the mail.
func TestReceiveFetchWaitsForTheSecondTry(t *testing.T) {
	shortUnread(t)
	setVar(t, &unreadRetryFirst, 2*time.Second)
	setVar(t, &unreadRetryMax, 2*time.Second)
	g := newRig(t, 0)
	p := g.hold()
	failing, reads := failReads(t, tkey("b"))
	forget(p.ep, tkey("b"), identity(t, g.f.creds["b"]).User)
	g.send("late")
	untilWithin(t, 10*time.Second, "the first try", func() bool { return reads.Load() > 0 }, p.log.String)
	failing.Store(false)
	got, err := p.r.Fetch(ctxFor(t, 10*time.Second), 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("Fetch: %d mails, %v; want the one tried again\nlog:\n%s", len(got), err, p.log)
	}
}

// A mail already sent several times does not hold Fetch up after one failed try: the second is far off.
func TestReceiveFetchPastAMailSentOften(t *testing.T) {
	shortUnread(t)
	setVar(t, &unreadRetryFirst, 5*time.Second)
	setVar(t, &unreadRetryMax, 5*time.Second)
	g := newRig(t, 0)
	p := g.open(g.line.url())
	seq := g.send("often")
	ctx := context.Background()
	cons, err := g.js.Consumer(ctx, taddr("a").InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	for range unreadWaitDeliveries { // sent and handed back before the program receives
		m, err := cons.Next(jetstream.FetchMaxWait(5 * time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Nak(); err != nil {
			t.Fatal(err)
		}
	}
	failing, _ := failReads(t, tkey("b"))
	forget(p.ep, tkey("b"), identity(t, g.f.creds["b"]).User)
	p = g.take(p)
	start := time.Now()
	got, err := p.r.Fetch(ctxFor(t, 10*time.Second), 10)
	if d := time.Since(start); err != nil || len(got) != 0 || d > 3*time.Second {
		t.Fatalf("Fetch: %d mails, %v after %v; want none, at once\nlog:\n%s", len(got), err, d, p.log)
	}
	failing.Store(false)
	g.confirm(p, g.next(p, seq))
	g.wantUnconfirmed(0)
}

// A mail put back twice waits once.
func TestReceivePutBackTwice(t *testing.T) {
	g := newRig(t, 0)
	p := g.hold()
	seq := g.send("one")
	m := g.next(p, seq)
	p.r.PutBack(m)
	p.r.PutBack(m)
	m = g.next(p, seq)
	g.nothing(p, 300*time.Millisecond)
	g.wantUnconfirmed(1)
	g.confirm(p, m)
}

// The mailbox is gone after a reconnect: said once.
func TestReceiveMailboxGone(t *testing.T) {
	setVar(t, &receiveRetry, 100*time.Millisecond)
	g := newRig(t, 0)
	p := g.hold()
	g.confirm(p, g.next(p, g.send("one")))
	g.reconnect(p, func() {
		if err := g.js.DeleteStream(context.Background(), taddr("a").InboxStream()); err != nil {
			t.Fatal(err)
		}
	})
	const line = "the inbox cannot be read; tried again"
	untilWithin(t, 10*time.Second, "told", func() bool { return strings.Contains(p.log.String(), line) }, p.log.String)
	time.Sleep(500 * time.Millisecond) // several tries: nothing to wait for
	if n := strings.Count(p.log.String(), line); n != 1 {
		t.Fatalf("told %d times:\n%s", n, p.log)
	}
}

// No Confirm goes out once the receiver gives up, also while the mail is being handed back.
func TestReceiveNoConfirmWhileGivingUp(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, time.Hour)
	setVar(t, &receiveTidy, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	g := newRig(t, 0)
	p := g.hold()
	m := g.next(p, g.send("one"))
	held := newHeldAt(t)
	p.r.mu.Lock()
	p.r.list[0] = &receiveEntry{msg: stuckNak{h: held}} // handed back first: m is not yet when the handing back is held
	p.r.mu.Unlock()
	gaveUp := held.start(t, func() error { p.r.giveUp(); return nil })
	wantLost(t, "Confirm", p.r.Confirm(ctxFor(t, 10*time.Second), m))
	g.wantUnconfirmed(1)
	held.release()
	<-gaveUp
}

// The mailbox is made anew while so much mail waits that nothing is asked of the server: the receiver gives up, and the
// new mail with the number of an old one is not acknowledged.
func TestReceiveMadeAnewWithMailWaiting(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, time.Hour)
	setVar(t, &receiveTidy, 200*time.Millisecond)
	g := newRig(t, 0)
	for range pullMessages + 1 {
		g.send("old")
	}
	p := g.hold()
	g.waiting(p, pullMessages)
	old := g.next(p, 1)
	ctx := context.Background()
	stream := taddr("a").InboxStream()
	st, err := g.js.Stream(ctx, stream)
	if err != nil {
		t.Fatal(err)
	}
	scfg, ccfg := st.CachedInfo().Config, g.info().Config
	if err := g.js.DeleteStream(ctx, stream); err != nil {
		t.Fatal(err)
	}
	if _, err := g.js.CreateStream(ctx, scfg); err != nil {
		t.Fatal(err)
	}
	g.createConsumer(ccfg)
	if seq := g.send("new"); seq != 1 {
		t.Fatalf("the new mail is #%d, want #1", seq)
	}
	untilWithin(t, 10*time.Second, "the name given back", func() bool { return p.ep.leaseGone.Load() }, p.log.String)
	wantLost(t, "Confirm", p.r.Confirm(ctxFor(t, 10*time.Second), old))
	g.wantUnconfirmed(1)
}
