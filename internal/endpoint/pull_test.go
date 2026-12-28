package endpoint

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// pullWorld is a stream with one consumer on a server of its own, and what the loop asks for.
type pullWorld struct {
	t    *testing.T
	e    *testenv.Env
	nc   *nats.Conn
	js   jetstream.JetStream
	cons jetstream.Consumer

	mu   sync.Mutex
	asks []map[string]any
	got  []string
	log  []string
}

func newPullWorld(t *testing.T) *pullWorld {
	t.Helper()
	e := testenv.Start(t)
	nc := e.Conn(t, e.AdminCreds)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	w := &pullWorld{t: t, e: e, nc: nc, js: js}
	if _, err := w.js.CreateStream(context.Background(), jetstream.StreamConfig{Name: "S", Subjects: []string{"s.>"}}); err != nil {
		t.Fatal(err)
	}
	w.consumer(30 * time.Second)
	if _, err := w.nc.Subscribe("$JS.API.CONSUMER.MSG.NEXT.>", func(m *nats.Msg) {
		var a map[string]any
		_ = json.Unmarshal(m.Data, &a)
		w.mu.Lock()
		w.asks = append(w.asks, a)
		w.mu.Unlock()
	}); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *pullWorld) consumer(ackWait time.Duration) {
	w.t.Helper()
	c, err := w.js.CreateOrUpdateConsumer(context.Background(), "S", jetstream.ConsumerConfig{Durable: "c", AckPolicy: jetstream.AckExplicitPolicy, AckWait: ackWait})
	if err != nil {
		w.t.Fatal(err)
	}
	w.cons = c
}

func (w *pullWorld) publish(h nats.Header, body string) {
	w.t.Helper()
	if _, err := w.js.PublishMsg(context.Background(), &nats.Msg{Subject: "s.x", Header: h, Data: []byte(body)}); err != nil {
		w.t.Fatal(err)
	}
}

// take is the handler: it notes the message, with its status when the body is empty, and acknowledges it.
func (w *pullWorld) take(m jetstream.Msg) {
	s := string(m.Data())
	if s == "" {
		s = "status " + m.Headers().Get("Status")
	}
	_ = m.Ack()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got = append(w.got, s)
}

func (w *pullWorld) logf(f string, a ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, fmt.Sprintf(f, a...))
}

func (w *pullWorld) pull(stream string, expires, heartbeat time.Duration, handle func(jetstream.Msg)) *inboxPull {
	w.t.Helper()
	p, err := pullInbox(w.nc, stream, "c", expires, heartbeat, handle, w.logf)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(p.Stop)
	return p
}

func (w *pullWorld) nAsks() int { w.mu.Lock(); defer w.mu.Unlock(); return len(w.asks) }
func (w *pullWorld) nGot() int  { w.mu.Lock(); defer w.mu.Unlock(); return len(w.got) }
func (w *pullWorld) lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.log)
}

func (w *pullWorld) unacked() (unacked, pending int) {
	w.t.Helper()
	i, err := w.cons.Info(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return i.NumAckPending, int(i.NumPending)
}

// soon is until with room for a loaded host and for the 30 s after which a message comes again.
func soon(t *testing.T, what string, cond func() bool) {
	t.Helper()
	untilWithin(t, 60*time.Second, what, cond, nil)
}

func waitClosed(t *testing.T, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatal("not closed")
	}
}

// The loop asks for the same as the library's Consume did, which it replaces: the same requests for the same mail, and as
// seldom when there is none.
func TestPullAsksAsTheLibraryDid(t *testing.T) {
	t.Parallel()
	const mails = 230
	run := func(expires, heartbeat, idle time.Duration, library bool) []map[string]any {
		w := newPullWorld(t)
		if library {
			cc, err := w.cons.Consume(w.take, jetstream.PullMaxMessages(100), jetstream.PullExpiry(expires), jetstream.PullHeartbeat(heartbeat))
			if err != nil {
				t.Fatal(err)
			}
			defer cc.Stop()
		} else {
			defer w.pull("S", expires, heartbeat, w.take).Stop()
		}
		soon(t, "the first request", func() bool { return w.nAsks() == 1 })
		if idle > 0 {
			time.Sleep(idle)
		} else {
			for i := range mails {
				w.publish(nil, fmt.Sprint(i))
			}
			soon(t, "all mail", func() bool { return w.nGot() == mails })
			time.Sleep(200 * time.Millisecond)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.asks
	}
	want, got := run(pullExpires, pullHeartbeat, 0, true), run(pullExpires, pullHeartbeat, 0, false)
	if len(want) < 4 || !slices.EqualFunc(got, want, func(a, b map[string]any) bool { return fmt.Sprint(a) == fmt.Sprint(b) }) {
		t.Errorf("for %d mails the loop asks\n%v\nand the library asked\n%v", mails, got, want)
	}
	const idle = 5500 * time.Millisecond
	want, got = run(2*time.Second, time.Second, idle, true), run(2*time.Second, time.Second, idle, false)
	if len(got) != len(want) || fmt.Sprint(got[0]) != fmt.Sprint(want[0]) {
		t.Errorf("in %v without mail the loop asks %d times, the library asked %d times", idle, len(got), len(want))
	}
}

// hiddenByTheLibrary is stored messages that jetstream's own readers take for the server's word, or let change how they
// ask.
var hiddenByTheLibrary = []struct {
	name string
	h    nats.Header
	body string
	n    int
}{
	{"400", nats.Header{"Status": {"400"}}, "", 1},
	{"409 consumer deleted", nats.Header{"Status": {"409"}, "Description": {"Consumer Deleted"}}, "", 1},
	{"408 with a bad number", nats.Header{"Status": {"408"}, "Nats-Pending-Messages": {"x"}}, "", 1},
	{"100, a hundred times", nats.Header{"Status": {"100"}}, "", 100},
	{"100, a thousand times", nats.Header{"Status": {"100"}}, "", 1000},
	{"pin id", nats.Header{"Nats-Pin-Id": {"x"}}, "text", 1},
	{"503", nats.Header{"Status": {"503"}}, "", 1},
}

// Every stored message reaches the handler, in its order, whatever it says of itself.
func TestPullHandsOverEveryStoredMessage(t *testing.T) {
	t.Parallel()
	w := newPullWorld(t)
	var want []string
	for _, c := range hiddenByTheLibrary {
		for range min(c.n, 120) {
			w.publish(c.h, c.body)
			want = append(want, map[bool]string{true: "status " + c.h.Get("Status"), false: c.body}[c.body == ""])
		}
		w.publish(nil, "after "+c.name)
		want = append(want, "after "+c.name)
	}
	w.pull("S", pullExpires, pullHeartbeat, w.take)
	soon(t, "all messages", func() bool { return w.nGot() >= len(want) })
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Equal(w.got, want) {
		t.Errorf("got\n%v\nwant\n%v", w.got, want)
	}
	for _, a := range w.asks {
		if _, pinned := a["id"]; pinned {
			t.Errorf("a request with a pin id from a mail: %v", a)
		}
	}
	if len(w.log) > 0 {
		t.Errorf("log: %q", w.log)
	}
}

// What the server says of a request, said here by a stand-in for the consumer.
func TestPullHearsTheServer(t *testing.T) {
	t.Parallel()
	const hb = 500 * time.Millisecond
	for _, c := range []struct {
		name string
		h    nats.Header
		next time.Duration // when the loop asks again; 0 is at once
		n    float64
	}{
		{"request timeout, nothing sent", nats.Header{"Status": {"408"}, "Nats-Pending-Messages": {"100"}}, 0, 100},
		{"request timeout, some sent", nats.Header{"Status": {"408"}, "Nats-Pending-Messages": {"60"}}, 0, 60},
		{"request timeout, most sent", nats.Header{"Status": {"408"}, "Nats-Pending-Messages": {"20"}}, 2 * hb, 100},
		{"request timeout, no number", nats.Header{"Status": {"408"}, "Nats-Pending-Messages": {"-7"}}, 2 * hb, 100},
		{"leadership change", nats.Header{"Status": {"409"}, "Description": {"Leadership Change"}}, 0, 100},
		{"server shutdown", nats.Header{"Status": {"409"}, "Description": {"Server Shutdown"}}, 2 * hb, 100},
		{"an unknown word", nats.Header{"Status": {"499"}}, 2 * hb, 100},
		{"nothing at all", nil, 2 * hb, 100},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newPullWorld(t)
			type ask struct {
				at time.Time
				n  float64
			}
			asks := make(chan ask, 10)
			if _, err := w.nc.Subscribe("$JS.API.CONSUMER.MSG.NEXT.none.c", func(m *nats.Msg) {
				var a map[string]any
				_ = json.Unmarshal(m.Data, &a)
				first := len(asks) == 0 && w.nGot() == 0
				w.mu.Lock()
				w.got = append(w.got, "ask")
				w.mu.Unlock()
				asks <- ask{time.Now(), a["batch"].(float64)}
				if first && c.h != nil {
					_ = w.nc.PublishMsg(&nats.Msg{Subject: m.Reply, Header: c.h})
				}
			}); err != nil {
				t.Fatal(err)
			}
			w.pull("none", 2*hb, hb, w.take)
			one, two := <-asks, <-asks // each noted a little after it was sent
			if wait := two.at.Sub(one.at); wait < c.next-hb/2 || c.next == 0 && wait > hb || two.n != c.n {
				t.Errorf("asked for %v more after %v, want %v after %v", two.n, wait, c.n, c.next)
			}
		})
	}

	t.Run("heartbeats", func(t *testing.T) {
		t.Parallel()
		w := newPullWorld(t)
		if _, err := w.nc.Subscribe("$JS.API.CONSUMER.MSG.NEXT.none.c", func(m *nats.Msg) {
			for range 6 {
				_ = w.nc.PublishMsg(&nats.Msg{Subject: m.Reply, Header: nats.Header{"Status": {"100"}, "Description": {"Idle Heartbeat"}}})
				_ = w.nc.Flush()
				time.Sleep(hb)
			}
		}); err != nil {
			t.Fatal(err)
		}
		w.pull("none", 2*hb, hb, w.take)
		time.Sleep(5 * hb)
		if n := w.nAsks(); n != 1 {
			t.Errorf("asked %d times while the server said that the request stands", n)
		}
	})

	t.Run("messages that are none", func(t *testing.T) {
		t.Parallel()
		w := newPullWorld(t)
		if _, err := w.nc.Subscribe("$JS.API.CONSUMER.MSG.NEXT.none.c", func(m *nats.Msg) {
			for _, x := range []*nats.Msg{
				{Subject: m.Reply}, {Subject: m.Reply, Data: []byte("a")}, {Subject: m.Reply, Reply: "x", Data: []byte("b")},
			} {
				_ = w.nc.PublishMsg(x)
			}
		}); err != nil {
			t.Fatal(err)
		}
		p := w.pull("none", time.Minute, 30*time.Second, w.take)
		// The server lets no client send this one.
		p.receive(&nats.Msg{Subject: p.sub.Subject, Reply: ackPrefix + "S.c.1.1.1.1.0", Data: []byte("the inbox's own subject"), Sub: p.sub})
		time.Sleep(500 * time.Millisecond)
		if w.nGot() != 0 || w.nAsks() != 1 {
			t.Errorf("handed over %d of them, asked %d times", w.nGot(), w.nAsks())
		}
	})
}

// A reply subject that is no message's does not stop the loop, and what came with it is not handled.
func TestPullSurvivesAMalformedReply(t *testing.T) {
	t.Parallel()
	w := newPullWorld(t)
	p := w.pull("S", pullExpires, pullHeartbeat, w.take)
	replies := []string{ackPrefix, ackPrefix + "x", ackPrefix + "a.b.c.d.e.f.g.h.i.j.k.l.m", ackPrefix + ".......", ackPrefix + "T.c.1.1.1.1.0", ackPrefix + "S.d.1.1.1.1.0"}
	for _, r := range replies {
		p.receive(&nats.Msg{Subject: "s.x", Reply: r, Sub: p.sub})
		p.receive(&nats.Msg{Subject: "s.x", Reply: r})
	}
	w.publish(nil, "last")
	soon(t, "the mail after them", func() bool { return w.nGot() > 0 })
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Equal(w.got, []string{"last"}) {
		t.Errorf("handled %q", w.got)
	}
}

// The subject the loop listens on ends in 128 random bits. A NUID, which nc.NewInbox takes, can be computed from another
// one of the same process, and every heartbeat carries one.
func TestPullListensWhereNobodyCanGuess(t *testing.T) {
	t.Parallel()
	w := newPullWorld(t)
	var last string
	for range 2 {
		p := w.pull("S", pullExpires, pullHeartbeat, w.take)
		dot := strings.LastIndex(p.sub.Subject, ".")
		tok := p.sub.Subject[dot+1:]
		if raw, err := hex.DecodeString(tok); err != nil || len(raw) != 16 {
			t.Errorf("the last token of %q is not 16 random bytes", p.sub.Subject)
		}
		if tok == last {
			t.Errorf("the same token twice: %q", tok)
		}
		last = tok
	}
}

// What another consumer delivers to the loop's subject is not handled, not acknowledged and not counted.
func TestPullIgnoresWhatAnotherConsumerDelivers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newPullWorld(t)
	if _, err := w.js.CreateStream(ctx, jetstream.StreamConfig{Name: "OTHER", Subjects: []string{"o.>"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.js.Publish(ctx, "o.x", []byte("foreign")); err != nil {
		t.Fatal(err)
	}
	p := w.pull("S", pullExpires, pullHeartbeat, w.take)
	w.publish(nil, "one")
	soon(t, "the first mail", func() bool { return w.nGot() == 1 })
	asked := func() int { p.mu.Lock(); defer p.mu.Unlock(); return p.asked }
	soon(t, "it is counted", func() bool { return asked() == pullMessages-1 })
	for _, c := range []struct{ stream, consumer string }{{"OTHER", "c"}, {"S", "d"}} { // the same name, the same stream
		cons, err := w.js.CreateConsumer(ctx, c.stream, jetstream.ConsumerConfig{Durable: c.consumer, AckPolicy: jetstream.AckExplicitPolicy})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.nc.PublishRequest("$JS.API.CONSUMER.MSG.NEXT."+c.stream+"."+c.consumer, p.sub.Subject, []byte(`{"batch":1,"no_wait":true}`)); err != nil {
			t.Fatal(err)
		}
		soon(t, "the delivery", func() bool { i, err := cons.Info(ctx); return err == nil && i.Delivered.Consumer == 1 })
		if err := w.nc.Flush(); err != nil {
			t.Fatal(err)
		}
		if i, err := cons.Info(ctx); err != nil || i.NumAckPending != 1 {
			t.Errorf("%s %s: acknowledged: %+v %v", c.stream, c.consumer, i, err)
		}
	}
	if n := asked(); n != pullMessages-1 {
		t.Errorf("%d messages asked for, want %d", n, pullMessages-1)
	}
	w.publish(nil, "two")
	soon(t, "the mail after them", func() bool { return w.nGot() > 1 })
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Equal(w.got, []string{"one", "two"}) {
		t.Errorf("handled %q", w.got)
	}
}

// The consumer is gone: one line, no more requests, and no loop.
func TestPullWithoutItsConsumer(t *testing.T) {
	t.Parallel()
	const hb = 500 * time.Millisecond
	t.Run("deleted while the loop waits", func(t *testing.T) {
		t.Parallel()
		w := newPullWorld(t)
		p := w.pull("S", 2*hb, hb, w.take)
		soon(t, "the first request", func() bool { return w.nAsks() == 1 })
		if err := w.js.DeleteConsumer(context.Background(), "S", "c"); err != nil {
			t.Fatal(err)
		}
		waitClosed(t, p.Closed())
		n := w.nAsks()
		time.Sleep(5 * hb)
		if l := w.lines(); len(l) != 1 || !strings.Contains(l[0], "Consumer Deleted") || w.nAsks() != n {
			t.Errorf("%d requests after the end, log %q", w.nAsks()-n, l)
		}
		p.Stop() // as serve does at its end
		p.Drain()
	})
	t.Run("never there", func(t *testing.T) {
		t.Parallel()
		w := newPullWorld(t)
		alone := testenv.Start(t) // without the world's own listener, which counts as an answer
		nc := alone.Conn(t, alone.AdminCreds)
		js, err := jetstream.New(nc)
		if err != nil {
			t.Fatal(err)
		}
		p, err := pullInbox(nc, "S", "c", 2*hb, hb, w.take, w.logf)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Stop()
		out := nc.Stats().OutMsgs
		time.Sleep(9 * hb)
		if n := nc.Stats().OutMsgs - out; n < 3 || n > 5 {
			t.Errorf("%d requests in %v, want one every %v", n, 9*hb, 2*hb)
		}
		if l := w.lines(); len(l) != 1 || !strings.Contains(l[0], "tried again every 1s") {
			t.Errorf("log %q", l)
		}
		// It comes back: so does the mail.
		if _, err := js.CreateStream(context.Background(), jetstream.StreamConfig{Name: "S", Subjects: []string{"s.>"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := js.CreateConsumer(context.Background(), "S", jetstream.ConsumerConfig{Durable: "c", AckPolicy: jetstream.AckExplicitPolicy}); err != nil {
			t.Fatal(err)
		}
		if _, err := js.Publish(context.Background(), "s.x", []byte("back")); err != nil {
			t.Fatal(err)
		}
		soon(t, "the mail", func() bool { return w.nGot() == 1 })
	})
}

// Drain hands over all that was received, Stop nothing more; neither asks again, and what was not handled comes to the
// next reader.
func TestPullDrainAndStop(t *testing.T) {
	t.Parallel()
	for _, drain := range []bool{true, false} {
		t.Run(fmt.Sprintf("drain %v", drain), func(t *testing.T) {
			t.Parallel()
			const mails = 80 // more than half of what the loop asks for: without the end it would ask again
			w := newPullWorld(t)
			w.consumer(3 * time.Second)
			for i := range mails {
				w.publish(nil, fmt.Sprint(i))
			}
			entered, release := make(chan struct{}, mails), make(chan struct{})
			p := w.pull("S", pullExpires, pullHeartbeat, func(m jetstream.Msg) {
				entered <- struct{}{}
				<-release
				_ = m.Nak()
				w.mu.Lock()
				defer w.mu.Unlock()
				w.got = append(w.got, string(m.Data()))
			})
			<-entered
			soon(t, "all received", func() bool { n, _, _ := p.sub.Pending(); return n >= mails-1 })
			soon(t, "the request noted", func() bool { return w.nAsks() == 1 })
			if drain {
				p.Drain()
			} else {
				p.Stop()
			}
			select {
			case <-p.Closed():
				t.Error("closed while a message was being handled")
			case <-time.After(200 * time.Millisecond):
			}
			close(release)
			waitClosed(t, p.Closed())
			want := map[bool]int{true: mails, false: 1}[drain]
			if w.nGot() != want || w.nAsks() != 1 {
				t.Errorf("handled %d, want %d; asked %d times more", w.nGot(), want, w.nAsks()-1)
			}
			seen := map[string]bool{}
			w.pull("S", pullExpires, pullHeartbeat, func(m jetstream.Msg) {
				_ = m.Ack()
				w.mu.Lock()
				defer w.mu.Unlock()
				seen[string(m.Data())] = true
			})
			start := time.Now()
			soon(t, "the next reader has them all", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(seen) == mails })
			if d := time.Since(start); drain && d > 2*time.Second {
				t.Errorf("the next reader waited %v for what was given back", d)
			}
		})
	}
}

// After a restart of the server the loop goes on, also when messages and requests were under way, and each acknowledged
// message comes once.
func TestPullAfterAServerRestart(t *testing.T) {
	t.Parallel()
	w := newPullWorld(t)
	w.pull("S", pullExpires, pullHeartbeat, w.take)
	const each = 70
	for round := range 3 {
		for i := range each {
			w.publish(nil, fmt.Sprintf("%d/%d", round, i))
		}
		// The missed heartbeats would do it too, but only after 30 s.
		untilWithin(t, 20*time.Second, "the mail of a round", func() bool { return w.nGot() >= each*(round+1) }, nil)
		soon(t, "all acknowledged", func() bool { u, p := w.unacked(); return u+p == 0 })
		w.e.Restart(t)
		soon(t, "the connection", w.nc.IsConnected)
		soon(t, "the stream", func() bool { _, err := w.js.Stream(context.Background(), "S"); return err == nil })
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.got) != 3*each || w.got[0] != "0/0" || w.got[len(w.got)-1] != fmt.Sprintf("2/%d", each-1) {
		t.Errorf("%d messages, want %d in their order", len(w.got), 3*each)
	}
}

// Mail goes on after a message that the library hides, in the running session and in the next one, and the message is
// refused and acknowledged.
func TestMailGoesOnAfterAMessageThatLooksLikeTheServers(t *testing.T) {
	t.Parallel()
	for _, c := range hiddenByTheLibrary {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "a", "b")
			cfg := f.cfgState("a", t.TempDir(), false)
			b := f.client(t, "b")
			nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
			mail := func(s string) {
				t.Helper()
				if _, err := b.Send(context.Background(), tdot("a"), s, 0); err != nil {
					t.Fatal(err)
				}
			}
			// A thousand refused messages are taken one by one: under the race detector on a loaded CI host that has taken
			// more than 60 s, although mail arrived and the acknowledged position kept moving (issue #3317).
			limit := 60 * time.Second // as soon
			if c.n == 1000 {
				limit = 3 * time.Minute
			}
			arrives := func(ev *events, s string) {
				t.Helper()
				untilWithin(t, limit, s, func() bool { return strings.Contains(strings.Join(ev.all(), "\n"), s) }, nil)
			}
			plant := func() {
				t.Helper()
				for range c.n {
					if _, err := nc.RequestMsg(&nats.Msg{Subject: taddr("a").MailSubject(), Header: c.h, Data: []byte(c.body)}, 10*time.Second); err != nil {
						t.Fatal(err)
					}
				}
			}
			none := func() bool { _, un := malformedConsumerState(t, f, "a"); return un == 0 }

			_, ev, _, stop, _ := serveLogged(t, cfg, nil)
			mail("mail-one")
			arrives(ev, "mail-one")
			plant()
			for _, s := range []string{"mail-two", "mail-three"} { // a pin id let one more through
				mail(s)
				arrives(ev, s)
			}
			untilWithin(t, limit, "all acknowledged", none, nil)
			stop()
			plant() // while nobody serves
			mail("mail-four")
			_, ev, _, _, _ = serveLogged(t, cfg, nil)
			arrives(ev, "mail-four")
			untilWithin(t, limit, "all acknowledged", none, nil)
		})
	}
}

// Another endpoint has the server deliver mail of its own inbox to the subject a session listens on. The session does not
// handle it, so the numbers of those messages are not on its list of refused mail, and its next mail arrives.
func TestMailGoesOnAfterADeliveryFromAnotherInbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, "a", "b", "c")
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	c := f.client(t, "c")
	mail := func(to, s string) {
		t.Helper()
		if _, err := c.Send(ctx, tdot(to), s, 0); err != nil {
			t.Fatal(err)
		}
	}
	inbox := make(chan string, 100)
	admin := f.e.Conn(t, f.e.AdminCreds)
	if _, err := admin.Subscribe("$JS.API.CONSUMER.MSG.NEXT."+taddr("a").InboxStream()+".*", func(m *nats.Msg) { inbox <- m.Reply }); err != nil {
		t.Fatal(err)
	}
	if err := admin.Flush(); err != nil {
		t.Fatal(err)
	}
	ep, ev, logs, _, _ := serveLogged(t, f.cfgState("a", t.TempDir(), false), nil)
	mail("a", "mail-one")
	soon(t, "mail-one", func() bool { return strings.Contains(strings.Join(ev.all(), "\n"), "mail-one") })
	const n = 3
	for range n {
		mail("b", "not for a")
	}
	stream := taddr("b").InboxStream()
	if err := nc.PublishRequest("$JS.API.CONSUMER.MSG.NEXT."+stream+"."+store.Consumer, <-inbox, []byte(`{"batch":3,"no_wait":true}`)); err != nil {
		t.Fatal(err)
	}
	soon(t, "the delivery", func() bool { _, un := malformedConsumerState(t, f, "b"); return un == n })
	mail("a", "mail-two")
	soon(t, "mail-two", func() bool { return strings.Contains(strings.Join(ev.all(), "\n"), "mail-two") })
	for i := range uint64(n) {
		if ep.malformedListed(i + 1) {
			t.Errorf("#%d is on the list of refused mail", i+1)
		}
	}
	if all := strings.Join(ev.all(), "\n"); strings.Contains(all, "not for a") || strings.Contains(logs.String(), "refused") {
		t.Errorf("delivered %s\nlog %s", all, logs.String())
	}
}

// An inbox that the library's reader stopped at such a message starts again with this one.
func TestAnInboxThatWasStoppedStartsAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a", "b")
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	if _, err := nc.RequestMsg(&nats.Msg{Subject: taddr("a").MailSubject(), Header: nats.Header{"Status": {"400"}}}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client(t, "b").Send(context.Background(), tdot("a"), "behind it", 0); err != nil {
		t.Fatal(err)
	}
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	cons, err := js.Consumer(context.Background(), taddr("a").InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	cc, err := cons.Consume(func(jetstream.Msg) {}, jetstream.PullMaxMessages(100))
	if err != nil {
		t.Fatal(err)
	}
	waitClosed(t, cc.Closed()) // stopped, as before
	_, ev, _, _, _ := serveLogged(t, f.cfgState("a", t.TempDir(), false), nil)
	// What the old reader received comes again after the ack wait.
	soon(t, "the mail behind it", func() bool { return strings.Contains(strings.Join(ev.all(), "\n"), "behind it") })
	soon(t, "all acknowledged", func() bool { _, un := malformedConsumerState(t, f, "a"); return un == 0 })
}
