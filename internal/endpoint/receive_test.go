package endpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/store"
)

// cutProxy is a TCP proxy whose line can be broken (cut, until heal) or made to lose what the server says (mute).
type cutProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	down   bool
	muted  map[net.Conn]bool // by client side connection
	// deaf has the client read the server's word of a deleted consumer as a heartbeat, of the same length; lost counts
	// the words so changed.
	deaf bool
	lost int
}

func newCutProxy(t *testing.T, natsURL string) *cutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutProxy{ln: ln, target: strings.TrimPrefix(natsURL, "nats://"), muted: map[net.Conn]bool{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); p.cut() })
	return p
}

func (p *cutProxy) serve(cl net.Conn) {
	defer cl.Close()
	p.mu.Lock()
	if p.down {
		p.mu.Unlock()
		return
	}
	p.muted[cl] = false
	p.mu.Unlock()
	sv, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer sv.Close()
	go func() {
		_, _ = io.Copy(sv, cl)
		_ = sv.Close()
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := sv.Read(buf)
		p.mu.Lock()
		muted := p.muted[cl]
		if p.deaf {
			word, beat := []byte("409 Consumer Deleted"), []byte("100 Idle Heartbeat  ")
			p.lost += bytes.Count(buf[:n], word)
			copy(buf, bytes.ReplaceAll(buf[:n], word, beat))
		}
		p.mu.Unlock()
		if n > 0 && !muted {
			if _, werr := cl.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *cutProxy) url() string { return "nats://" + p.ln.Addr().String() }

func (p *cutProxy) mute() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.muted {
		p.muted[c] = true
	}
}

func (p *cutProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = true
	for c := range p.muted {
		_ = c.Close()
		delete(p.muted, c)
	}
}

func (p *cutProxy) heal() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = false
}

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// rig is the mailbox of "a", received as a program does: with no records, through a line that can be broken.
type rig struct {
	t     *testing.T
	f     *fixture
	line  *cutProxy
	js    jetstream.JetStream
	b     *Endpoint
	state string
	// unverified has the program accept unsigned mail.
	unverified bool
}

func newRig(t *testing.T, ackWait time.Duration) *rig {
	t.Helper()
	f := newFixture(t, "a", "b")
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	g := &rig{t: t, f: f, line: newCutProxy(t, f.e.URL), js: js, b: f.client(t, "b"), state: t.TempDir()}
	if ackWait > 0 {
		cfg := g.info().Config
		cfg.AckWait = ackWait
		if _, err := js.UpdateConsumer(context.Background(), taddr("a").InboxStream(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	return g
}

type program struct {
	ep  *Endpoint
	r   *Receiver
	log *logBuf
}

// open connects a program's endpoint through url; take takes the name and starts to receive.
func (g *rig) open(url string) program {
	g.t.Helper()
	cfg := g.f.cfg("a")
	cfg.URL, cfg.AcceptUnverified, cfg.StateDir = url, g.unverified, g.state
	l := &logBuf{}
	ep, err := OpenClientWith(context.Background(), cfg,
		ClientOptions{NoRecords: true, IgnoreAuthErrorAbort: true, Log: log.New(l, "", 0)})
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(ep.Close)
	return program{ep: ep, log: l}
}

func (g *rig) take(p program) program {
	g.t.Helper()
	if err := p.ep.TakeName(context.Background()); err != nil {
		g.t.Fatal(err)
	}
	r, err := p.ep.StartReceiving(context.Background())
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(r.Stop)
	p.r = r
	return p
}

func (g *rig) hold() program { g.t.Helper(); return g.take(g.open(g.line.url())) }

// freeName removes the name's entry, as its expiry would.
func (g *rig) freeName() {
	g.t.Helper()
	if err := putLeaseKV(g.t, g.f).Delete(context.Background(), tkey("a")); err != nil {
		g.t.Fatal(err)
	}
}

func (g *rig) info() *jetstream.ConsumerInfo {
	g.t.Helper()
	c, err := g.js.Consumer(context.Background(), taddr("a").InboxStream(), store.Consumer)
	if err != nil {
		g.t.Fatal(err)
	}
	return c.CachedInfo()
}

// unconfirmed is the server's count of mail that nobody has confirmed.
func (g *rig) unconfirmed() int { ci := g.info(); return ci.NumAckPending + int(ci.NumPending) }

func (g *rig) wantUnconfirmed(n int) {
	g.t.Helper()
	untilWithin(g.t, 10*time.Second, "unconfirmed mail", func() bool { return g.unconfirmed() == n }, nil)
}

func (g *rig) send(body string) uint64 {
	g.t.Helper()
	seq, err := g.b.Send(context.Background(), tdot("a"), body, 0)
	if err != nil {
		g.t.Fatal(err)
	}
	return seq
}

// reconnect breaks the line, does meanwhile, and lets the program's connection come back at once.
func (g *rig) reconnect(p program, meanwhile func()) {
	g.t.Helper()
	g.line.cut()
	untilWithin(g.t, 10*time.Second, "disconnect", func() bool { return !p.ep.nc.IsConnected() }, nil)
	if meanwhile != nil {
		meanwhile()
	}
	g.line.heal()
	untilWithin(g.t, 10*time.Second, "reconnect", func() bool {
		if p.ep.nc.Status() == nats.RECONNECTING {
			_ = p.ep.nc.ForceReconnect()
			time.Sleep(100 * time.Millisecond)
		}
		return p.ep.nc.IsConnected()
	}, nil)
}

func ctxFor(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func (g *rig) next(p program, seq uint64) *Received {
	g.t.Helper()
	m, err := p.r.Next(ctxFor(g.t, 10*time.Second))
	if err != nil {
		g.t.Fatalf("Next: %v\nlog:\n%s", err, p.log)
	}
	if m.Mail.Seq != seq {
		g.t.Fatalf("Next gave #%d, want #%d", m.Mail.Seq, seq)
	}
	return m
}

func (g *rig) nothing(p program, d time.Duration) {
	g.t.Helper()
	if m, err := p.r.Next(ctxFor(g.t, d)); !errors.Is(err, context.DeadlineExceeded) {
		g.t.Fatalf("Next gave %+v, %v; want nothing", m, err)
	}
}

func (g *rig) confirm(p program, m *Received) {
	g.t.Helper()
	if err := p.r.Confirm(ctxFor(g.t, 10*time.Second), m); err != nil {
		g.t.Fatalf("Confirm #%d: %v\nlog:\n%s", m.Mail.Seq, err, p.log)
	}
}

// deliverySpy notes which delivery of a mail the confirmed ack went to.
type deliverySpy struct {
	jetstream.Msg
	delivery *atomic.Uint64
}

func (s deliverySpy) DoubleAck(ctx context.Context) error {
	md, err := s.Metadata()
	if err != nil {
		return err
	}
	s.delivery.Store(md.NumDelivered)
	return s.Msg.DoubleAck(ctx)
}

func wantLost(t *testing.T, what string, err error) {
	t.Helper()
	var lost *LeaseLostError
	if !errors.As(err, &lost) {
		t.Fatalf("%s: %v, want the name lost", what, err)
	}
}

func TestReceive(t *testing.T) {
	setVar(t, &receiveWorking, 200*time.Millisecond)
	setVar(t, &receiveTry, time.Second)
	setVar(t, &receiveRetry, 200*time.Millisecond)
	setVar(t, &LeaseWatchEvery, time.Hour) // only a look at the moment of the act notices a takeover

	// 1 and the end: no nil without the server's answer, and Stop does not wait for a Confirm.
	t.Run("confirm", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		if _, err := p.ep.StartReceiving(context.Background()); err == nil {
			t.Fatal("a second Receiver started")
		}
		s1, s2 := g.send("one"), g.send("two")
		m1 := g.next(p, s1)
		if string(m1.Mail.Body) != "one" || m1.Subject != taddr("a").MailSubject() ||
			m1.Sender == "" || m1.PublicKey == "" || m1.Nonce == "" {
			t.Fatalf("received %+v", m1)
		}
		errs, both := make(chan error, 2), ctxFor(t, 10*time.Second)
		for range 2 { // two at once
			go func() { errs <- p.r.Confirm(both, m1) }()
		}
		for range 2 {
			if err := <-errs; err != nil {
				t.Errorf("Confirm #%d: %v\nlog:\n%s", m1.Mail.Seq, err, p.log)
			}
		}
		if n := g.unconfirmed(); n != 1 {
			t.Fatalf("after nil the server counts %d unconfirmed", n)
		}
		g.confirm(p, m1)
		m2 := g.next(p, s2)
		g.line.cut()
		if err := p.r.Confirm(ctxFor(t, time.Second), m2); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Confirm on a broken line: %v", err)
		}
		done := make(chan error)
		go func() { done <- p.r.Confirm(context.Background(), m2) }()
		time.Sleep(300 * time.Millisecond)
		g.reconnectAfterStop(p)
		if err := <-done; err == nil {
			t.Fatal("Confirm returned nil after Stop")
		}
		if _, err := p.r.Next(context.Background()); err == nil {
			t.Fatal("Next after Stop")
		}
		if _, err := p.r.Fetch(context.Background(), 1); err == nil {
			t.Fatal("Fetch after Stop")
		}
		g.confirm(p, m1) // confirmed stays confirmed
		if n := g.unconfirmed(); n != 1 {
			t.Fatalf("the server counts %d unconfirmed", n)
		}
	})

	// 2: the confirm arrives, the answer does not.
	t.Run("answer lost", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		m := g.next(p, g.send("one"))
		g.line.mute()
		done := make(chan error)
		go func() { done <- p.r.Confirm(ctxFor(t, 12*time.Second), m) }()
		g.wantUnconfirmed(0)
		select {
		case err := <-done:
			t.Fatalf("Confirm returned without an answer: %v", err)
		default:
		}
		g.reconnect(p, nil)
		if err := <-done; err != nil {
			t.Fatalf("Confirm: %v", err)
		}
		g.nothing(p, time.Second)
	})

	// 3: longer at work than the server waits.
	t.Run("long work", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, time.Second)
		p := g.hold()
		m := g.next(p, g.send("one"))
		g.nothing(p, 3*time.Second)
		if n := g.info().NumRedelivered; n != 0 {
			t.Fatalf("the server sent %d again", n)
		}
		g.confirm(p, m)
		g.wantUnconfirmed(0)
	})

	// 4 and b: the line is down longer than the server waits.
	t.Run("connection lost", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, time.Second)
		p := g.hold()
		late := func() { time.Sleep(1500 * time.Millisecond) }
		var s1 uint64
		got := make(chan *Received)
		go func() {
			m, err := p.r.Next(ctxFor(t, 12*time.Second))
			if err != nil {
				t.Errorf("Next over the cut: %v", err)
			}
			got <- m
		}()
		g.reconnect(p, func() { s1 = g.send("one"); late() })
		m1 := <-got
		if m1 == nil || m1.Mail.Seq != s1 {
			t.Fatalf("received %+v", m1)
		}
		g.reconnect(p, late) // during work
		g.nothing(p, 1500*time.Millisecond)
		g.confirm(p, m1)
		m2 := g.next(p, g.send("two"))
		done := make(chan error)
		g.reconnect(p, func() { // in Confirm
			go func() { done <- p.r.Confirm(ctxFor(t, 12*time.Second), m2) }()
			late()
		})
		if err := <-done; err != nil {
			t.Fatalf("Confirm over the cut: %v", err)
		}
		g.nothing(p, 1500*time.Millisecond)
		g.wantUnconfirmed(0)
	})

	// b: after the server sent a mail again, the confirm goes with the newest delivery.
	t.Run("sent again", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, time.Second)
		p := g.hold()
		m := g.next(p, g.send("one"))
		g.reconnect(p, func() { time.Sleep(1500 * time.Millisecond) })
		untilWithin(t, 5*time.Second, "sent again", func() bool { return g.info().NumRedelivered == 1 }, nil)
		untilWithin(t, 5*time.Second, "the newest delivery kept", func() bool {
			p.r.mu.Lock()
			defer p.r.mu.Unlock()
			md, err := m.en.msg.Metadata()
			return err == nil && md.NumDelivered == 2
		}, nil)
		g.nothing(p, 500*time.Millisecond)
		var acked atomic.Uint64
		p.r.mu.Lock()
		m.en.msg = deliverySpy{Msg: m.en.msg, delivery: &acked}
		p.r.mu.Unlock()
		g.confirm(p, m)
		g.wantUnconfirmed(0)
		if n := acked.Load(); n != 2 {
			t.Fatalf("the ack went to delivery %d, want the newest, 2", n)
		}
	})

	// 7 and Fetch.
	t.Run("close", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		var seqs []uint64
		for range 5 {
			seqs = append(seqs, g.send("mail"))
		}
		g.counted(seqs[4])
		p := g.hold()
		first, err := p.r.Fetch(ctxFor(t, 10*time.Second), 3)
		if err != nil || len(first) != 3 {
			t.Fatalf("Fetch: %d, %v", len(first), err)
		}
		rest, err := p.r.Fetch(ctxFor(t, 10*time.Second), 10)
		if err != nil || len(rest) != 2 {
			t.Fatalf("Fetch: %d, %v", len(rest), err)
		}
		for i, m := range append(first, rest...) {
			if m.Mail.Seq != seqs[i] {
				t.Fatalf("Fetch gave #%d at %d, want #%d", m.Mail.Seq, i, seqs[i])
			}
		}
		if none, err := p.r.Fetch(ctxFor(t, time.Second), 10); err != nil || len(none) != 0 {
			t.Fatalf("Fetch: %d, %v", len(none), err)
		}
		for _, m := range first {
			g.confirm(p, m)
		}
		p.ep.Close() // stops the Receiver before the name is given back
		p.r.Stop()
		start := time.Now()
		q := g.hold()
		back := map[uint64]bool{} // the server may send what was handed back in either order
		for range 2 {
			m, err := q.r.Next(ctxFor(t, 10*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			back[m.Mail.Seq] = true
		}
		if !back[seqs[3]] || !back[seqs[4]] {
			t.Fatalf("the next holder got %v", back)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("the next holder waited %s", d)
		}
	})

	// 8: the most the server has out at once.
	t.Run("limit", func(t *testing.T) {
		// Not parallel, for the time mash itself uses: at 200 ms, a thousand mails are 5000 messages a second.
		setVar(t, &receiveWorking, 10*time.Second)
		g := newRig(t, 0)
		max := g.info().Config.MaxAckPending
		subj := taddr("a").MailSubject()
		nc, id := g.f.e.ConnAs(t, g.f.creds["b"], tkey("b")), identity(t, g.f.creds["b"])
		for range max + 1 {
			h, err := id.Sign(subj, []byte("x"), tkey("b"), time.Now(), "")
			if err != nil {
				t.Fatal(err)
			}
			publishRaw(t, nc, subj, h.Encode(), "x")
		}
		p := g.hold()
		// The server's counts, without t, so that the goroutine below may ask too.
		counts := func() string {
			c, err := g.js.Consumer(ctxFor(t, 10*time.Second), taddr("a").InboxStream(), store.Consumer)
			if err != nil {
				return "no consumer info: " + err.Error()
			}
			ci := c.CachedInfo()
			return fmt.Sprintf("NumAckPending %d, NumPending %d, Delivered stream %d consumer %d",
				ci.NumAckPending, ci.NumPending, ci.Delivered.Stream, ci.Delivered.Consumer)
		}
		// About a second with free processors, a minute on a crowded machine: it fails when no mail comes any more.
		ctx, cancel := context.WithCancel(ctxFor(t, 5*time.Minute))
		defer cancel()
		// Beside the Fetch, watch how many mails are in, and end it early when no more come.
		var hundreds []string // when each 100 was in
		var stall, server, stacks string
		done, watched := make(chan struct{}), make(chan struct{})
		start := time.Now()
		go func() {
			defer close(watched)
			tick := time.NewTicker(500 * time.Millisecond)
			defer tick.Stop()
			seen, mark, last := 0, 100, start
			for over := false; !over; { // one last look after the Fetch
				select {
				case <-done:
					over = true
				case <-tick.C:
				}
				p.r.mu.Lock()
				n := p.r.open
				p.r.mu.Unlock()
				for ; mark <= max && n >= mark; mark += 100 {
					hundreds = append(hundreds, fmt.Sprintf("%d at %s", mark, time.Since(start).Round(time.Millisecond)))
				}
				if n > seen {
					seen, last = n, time.Now()
				} else if !over && n < max && time.Since(last) > 30*time.Second {
					stall, server = ", no new mail for 30 s", counts() // both read before the cancel
					// The server runs in this process: its goroutines are among these.
					b := make([]byte, 4<<20)
					stacks = "\n\n" + string(b[:runtime.Stack(b, true)])
					cancel()
					return
				}
			}
		}()
		got, err := p.r.Fetch(ctx, 2*max)
		took := time.Since(start)
		close(done)
		<-watched
		if server == "" {
			server = counts()
		}
		line := fmt.Sprintf("Fetch: %d, %v%s, after %s; %s; server: %s",
			len(got), err, stall, took.Round(time.Millisecond), strings.Join(hundreds, ", "), server)
		if stall != "" || err != nil || len(got) != max {
			t.Fatal(line + stacks)
		}
		if took > 20*time.Second {
			t.Log(line)
		}
		g.nothing(p, 500*time.Millisecond)
		start = time.Now()
		none, err := p.r.Fetch(ctxFor(t, 10*time.Second), 10)
		if err != nil || len(none) != 0 || time.Since(start) > 2*time.Second {
			t.Fatalf("Fetch at the limit: %d, %v after %s", len(none), err, time.Since(start))
		}
		g.confirm(p, got[0])
		g.next(p, uint64(max)+1)
	})

	// 9: what is refused is only logged.
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		files := func() (n int) {
			_ = filepath.WalkDir(g.state, func(_ string, d fs.DirEntry, _ error) error {
				if d != nil && !d.IsDir() {
					n++
				}
				return nil
			})
			return n
		}
		before := files()
		refused := len(g.f.publishUnverified(t, "a"))
		nc := g.f.e.ConnAs(t, g.f.creds["b"], tkey("b"))
		publishRaw(t, nc, taddr("a").MailSubject(), "not a header", "malformed")
		g.f.storeHidden(t, "b", "a", hiddenCases("a", 1, time.Now())["a line without a colon"], false) // not mail
		refused += 2
		good := g.send("good")
		m := g.next(p, good)
		g.wantUnconfirmed(1)
		g.confirm(p, m)
		g.wantUnconfirmed(0)
		g.nothing(p, 300*time.Millisecond)
		if n := strings.Count(p.log.String(), "refused message "); n != refused {
			t.Fatalf("%d refusals logged, want %d:\n%s", n, refused, p.log)
		}
		if n := files(); n != before {
			t.Fatalf("%d files written", n-before)
		}
	})

	// 10: a copy is dropped only once the first is with the program.
	t.Run("copy", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		subj := taddr("a").MailSubject()
		h, err := identity(t, g.f.creds["b"]).Sign(subj, []byte("twice"), tkey("b"), time.Now(), "")
		if err != nil {
			t.Fatal(err)
		}
		nc := g.f.e.ConnAs(t, g.f.creds["b"], tkey("b"))
		publishRaw(t, nc, subj, h.Encode(), "twice")
		publishRaw(t, nc, subj, h.Encode(), "twice")
		untilWithin(t, 5*time.Second, "both delivered", func() bool { return g.info().Delivered.Stream == 2 }, nil)
		time.Sleep(500 * time.Millisecond)
		if n := g.unconfirmed(); n != 2 {
			t.Fatalf("before anything was taken the server counts %d unconfirmed", n)
		}
		g.next(p, 1)
		g.nothing(p, 500*time.Millisecond)
		g.wantUnconfirmed(1)
		p.ep.Close() // the program ends without a confirm
		g.next(g.hold(), 1)
	})

	// c: a second program took the name while the first works on a mail.
	t.Run("still working after a takeover", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 2*time.Second)
		p := g.hold()
		seq := g.send("one")
		g.next(p, seq)
		g.freeName()
		g.next(g.hold(), seq)
	})

	// a: the name was free for a time.
	t.Run("free, nobody there", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		m1 := g.next(p, g.send("one"))
		var s2 uint64
		g.reconnect(p, func() { g.freeName(); s2 = g.send("two") })
		m2 := g.next(p, s2)
		g.confirm(p, m1)
		g.confirm(p, m2)
		g.nothing(p, 500*time.Millisecond)
		g.wantUnconfirmed(0)
		if en := readLease(t, putLeaseKV(t, g.f), tkey("a")); en.Instance != p.ep.instance {
			t.Fatalf("the name is held by %+v", en)
		}
	})
	wantGone := func(t *testing.T, p program) {
		t.Helper()
		_, err := p.r.Next(ctxFor(t, 10*time.Second))
		wantLost(t, "Next", err)
		wantLost(t, "KeepName", p.ep.KeepName(ctxFor(t, 5*time.Second)))
		_, err = p.r.Fetch(context.Background(), 1)
		wantLost(t, "Fetch", err)
	}
	t.Run("free, another received", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		kept := g.send("kept")
		m := g.next(p, kept)
		q := g.open(g.f.e.URL) // its line stays up
		g.reconnect(p, func() {
			g.freeName()
			q = g.take(q)
			g.confirm(q, g.next(q, g.send("theirs")))
			q.ep.Close()
		})
		wantGone(t, p)
		wantLost(t, "Confirm", p.r.Confirm(ctxFor(t, time.Second), m))
		g.next(g.hold(), kept) // at once: handed back, and the name is free
	})
	t.Run("free, mail on its way", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 3*time.Second)
		p := g.hold()
		g.confirm(p, g.next(p, g.send("one")))
		g.line.mute()
		seq := g.send("lost on the way")
		untilWithin(t, 5*time.Second, "delivered", func() bool { return g.info().Delivered.Stream == seq }, nil)
		g.reconnect(p, g.freeName)
		wantGone(t, p)
		g.next(g.hold(), seq)
	})
	t.Run("free, consumer made anew", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		g.reconnect(p, func() {
			g.freeName()
			cfg := g.info().Config
			stream := taddr("a").InboxStream()
			if err := g.js.DeleteConsumer(context.Background(), stream, store.Consumer); err != nil {
				t.Fatal(err)
			}
			if _, err := g.js.CreateConsumer(context.Background(), stream, cfg); err != nil {
				t.Fatal(err)
			}
		})
		wantGone(t, p)
	})
}

// reconnectAfterStop stops the receiver while its line is down, which must not wait, then mends the line.
func (g *rig) reconnectAfterStop(p program) {
	g.t.Helper()
	start := time.Now()
	p.r.Stop()
	p.r.Stop()
	if d := time.Since(start); d > 3*time.Second {
		g.t.Fatalf("Stop took %s", d)
	}
	g.line.heal()
}

// stuckLog holds every write from block on, as a terminal that nobody reads does.
type stuckLog struct {
	logBuf
	blocked atomic.Bool
	stuck   atomic.Int32 // writes held
	free    chan struct{}
}

func (l *stuckLog) Write(p []byte) (int, error) {
	if l.blocked.Load() {
		l.stuck.Add(1)
		<-l.free
	}
	return l.logBuf.Write(p)
}

// holdStuck is hold with a log that can be made to block for good (until the test ends).
func (g *rig) holdStuck() (program, *stuckLog) {
	g.t.Helper()
	p := g.open(g.line.url())
	l := &stuckLog{free: make(chan struct{})}
	p.ep.log.SetOutput(l)
	p = g.take(p)
	p.log = &l.logBuf                     // where the endpoint logs now
	g.t.Cleanup(func() { close(l.free) }) // first of the cleanups
	return p, l
}

// within runs f, which must be back in d.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return in %s", what, d)
	}
}

func (g *rig) deleteConsumer() jetstream.ConsumerConfig {
	g.t.Helper()
	cfg := g.info().Config
	if err := g.js.DeleteConsumer(context.Background(), taddr("a").InboxStream(), store.Consumer); err != nil {
		g.t.Fatal(err)
	}
	return cfg
}

func (g *rig) createConsumer(cfg jetstream.ConsumerConfig) {
	g.t.Helper()
	if _, err := g.js.CreateConsumer(context.Background(), taddr("a").InboxStream(), cfg); err != nil {
		g.t.Fatal(err)
	}
}

// A log that blocks holds up neither Stop nor the other calls.
func TestReceiveStuckLog(t *testing.T) {
	setVar(t, &receiveWorking, 100*time.Millisecond)
	setVar(t, &receiveRetry, 200*time.Millisecond)
	setVar(t, &LeaseWatchEvery, time.Hour)

	// run finds the name taken and sticks in the line about it.
	t.Run("in run", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p, l := g.holdStuck()
		seq := g.send("one")
		m := g.next(p, seq)
		l.blocked.Store(true)
		g.freeName()
		q := g.open(g.f.e.URL)
		if err := q.ep.TakeName(context.Background()); err != nil {
			t.Fatal(err)
		}
		untilWithin(t, 5*time.Second, "a line held", func() bool { return l.stuck.Load() > 0 }, nil)
		within(t, 3*time.Second, "Next, Fetch and Confirm", func() {
			_, err := p.r.Next(ctxFor(t, time.Second))
			wantLostHere(t, "Next", err)
			_, err = p.r.Fetch(ctxFor(t, time.Second), 1)
			wantLostHere(t, "Fetch", err)
			wantLostHere(t, "Confirm", p.r.Confirm(ctxFor(t, time.Second), m))
		})
		within(t, receiveStopWait+3*time.Second, "Stop", p.r.Stop)
		// Handed back: the next holder gets it at once, not after the server's 30 s.
		r, err := q.ep.StartReceiving(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Stop)
		q.r = r
		g.next(q, seq)
	})

	// The pull loop says that the consumer is gone while it holds its own lock, which Next needs to take mail.
	t.Run("in the pull loop", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p, l := g.holdStuck()
		s1, s2 := g.send("one"), g.send("two")
		untilWithin(t, 5*time.Second, "arrived", func() bool { return g.info().NumAckPending == 2 }, nil)
		time.Sleep(300 * time.Millisecond)
		l.blocked.Store(true)
		g.deleteConsumer()
		untilWithin(t, 5*time.Second, "a line held", func() bool { return l.stuck.Load() > 0 }, nil)
		within(t, 4*time.Second, "Next, Fetch and Confirm", func() {
			// Not g.next: this is not the test's goroutine.
			next := func(seq uint64) *Received {
				m, err := p.r.Next(ctxFor(t, 10*time.Second))
				if err != nil || m.Mail.Seq != seq {
					t.Errorf("Next gave %+v, %v; want #%d", m, err, seq)
					return nil
				}
				return m
			}
			m := next(s1)
			if m == nil || next(s2) == nil {
				return
			}
			if err := p.r.Confirm(ctxFor(t, time.Second), m); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Confirm with no answer from the server: %v", err)
			}
			if got, err := p.r.Fetch(ctxFor(t, time.Second), 1); len(got) != 0 || err == nil {
				t.Errorf("Fetch: %d mails, %v; want the consumer missed", len(got), err)
			}
			if _, err := p.r.Next(ctxFor(t, time.Second)); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Next: %v", err)
			}
		})
		within(t, receiveStopWait+3*time.Second, "Stop", p.r.Stop)
	})

	// The line about a copy that is dropped.
	t.Run("copy", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p, l := g.holdStuck()
		subj := taddr("a").MailSubject()
		h, err := identity(t, g.f.creds["b"]).Sign(subj, []byte("twice"), tkey("b"), time.Now(), "")
		if err != nil {
			t.Fatal(err)
		}
		nc := g.f.e.ConnAs(t, g.f.creds["b"], tkey("b"))
		publishRaw(t, nc, subj, h.Encode(), "twice")
		publishRaw(t, nc, subj, h.Encode(), "twice")
		g.next(p, 1)
		untilWithin(t, 5*time.Second, "both delivered", func() bool { return g.info().Delivered.Stream == 2 }, nil)
		time.Sleep(300 * time.Millisecond)
		l.blocked.Store(true)
		within(t, 4*time.Second, "Next", func() {
			if m, err := p.r.Next(ctxFor(t, time.Second)); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Next gave %+v, %v; want nothing", m, err)
			}
		})
		if l.stuck.Load() == 0 {
			t.Error("no line was held")
		}
		within(t, receiveStopWait+3*time.Second, "Stop", p.r.Stop)
	})
}

// Next is the one that finds the name taken: nothing else looks.
func TestReceiveStuckLogInNext(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	g := newRig(t, 0)
	p, l := g.holdStuck()
	g.send("one")
	untilWithin(t, 5*time.Second, "arrived", func() bool { return g.info().NumAckPending == 1 }, nil)
	time.Sleep(300 * time.Millisecond)
	l.blocked.Store(true)
	g.freeName()
	q := g.open(g.f.e.URL)
	if err := q.ep.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * leaseConfirmFor)
	within(t, 4*time.Second, "Next", func() {
		m, err := p.r.Next(ctxFor(t, time.Second))
		if m != nil {
			t.Errorf("Next gave #%d", m.Mail.Seq)
		}
		wantLostHere(t, "Next", err)
	})
}

// wantLostHere is wantLost for another goroutine than the test's.
func wantLostHere(t *testing.T, what string, err error) {
	var lost *LeaseLostError
	if !errors.As(err, &lost) {
		t.Errorf("%s: %v, want the name lost", what, err)
	}
}

// The name runs out just after it was read, and another receives and gives it back before the consumer is asked.
func TestReceiveNameFreeAfterTheRead(t *testing.T) {
	setVar(t, &receiveRetry, 200*time.Millisecond)
	setVar(t, &LeaseWatchEvery, time.Hour)
	g := newRig(t, 0)
	p := g.hold()
	g.confirm(p, g.next(p, g.send("one")))
	q := g.open(g.f.e.URL)
	reached, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	p.ep.live.mu.Lock()
	p.ep.live.get = func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
		cur, err := p.ep.leaseKV.Get(ctx, key)
		if once.CompareAndSwap(false, true) {
			close(reached)
			<-release
		}
		return cur, err
	}
	p.ep.live.mu.Unlock()
	p.r.freed <- struct{}{} // the loop ends and is started again, with a read of the name
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the name was not read")
	}
	g.freeName()
	q = g.take(q)
	g.confirm(q, g.next(q, g.send("theirs")))
	q.ep.Close()
	close(release)
	time.Sleep(time.Second)
	p.r.renewNow() // the refresh that finds the name free, if none has yet
	_, err := p.r.Next(ctxFor(t, 5*time.Second))
	wantLost(t, "Next", err)
}

func (g *rig) listed(p program) int {
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	return len(p.r.list)
}

// What is confirmed leaves the list; what is not stays, and can be confirmed.
func TestReceiveListDoesNotGrow(t *testing.T) {
	setVar(t, &receiveTidy, 200*time.Millisecond)
	setVar(t, &receiveWorking, 200*time.Millisecond)
	g := newRig(t, 2*time.Second)
	p := g.hold()
	oldest := g.next(p, g.send("oldest"))
	for range 300 {
		g.confirm(p, g.next(p, g.send("mail")))
	}
	untilWithin(t, 5*time.Second, "one on the list", func() bool { return g.listed(p) == 1 }, nil)
	g.nothing(p, 3*time.Second) // longer than the server waits
	g.confirm(p, oldest)
	g.wantUnconfirmed(0)
	untilWithin(t, 5*time.Second, "an empty list", func() bool { return g.listed(p) == 0 }, nil)
}

// lateDelivery is a delivery that was sent before the mail was confirmed and arrives after it.
type lateDelivery struct {
	jetstream.Msg
	stream, consumer uint64
	at               time.Time
}

func (d lateDelivery) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: d.stream, Consumer: d.consumer},
		Timestamp: d.at}, nil
}

func (d lateDelivery) Ack() error { return nil }

// A confirmed mail stays listed while a delivery of it may be on its way. Unsigned: the seen set does not know it.
func TestReceiveKeepsWhatIsOnItsWay(t *testing.T) {
	setVar(t, &receiveTidy, time.Hour) // the test tidies itself
	g := newRig(t, 0)
	g.unverified = true
	p := g.hold()
	publishRaw(t, g.f.e.ConnAs(t, g.f.creds["b"], tkey("b")), taddr("a").MailSubject(), "", "unsigned")
	first := g.next(p, 1)
	g.confirm(p, first)
	sent := g.info().Delivered.Consumer
	p.r.mu.Lock()
	p.r.top = sent - 1 // the last delivery has not arrived
	p.r.mu.Unlock()
	p.r.dropDone()
	if n := g.listed(p); n != 1 {
		t.Fatalf("%d on the list while a delivery is on its way", n)
	}
	if p.r.arrive(lateDelivery{stream: 1, consumer: sent, at: first.Mail.At}) {
		t.Fatal("the late delivery waits to be handed out")
	}
	g.nothing(p, 300*time.Millisecond)
	p.r.dropDone()
	if n := g.listed(p); n != 0 {
		t.Fatalf("%d on the list after the delivery arrived", n)
	}
}

// The seen set is pruned under mu: the floor it gets is the remembered one, and the server is not asked.
func TestReceiveAckFloorIsRemembered(t *testing.T) {
	setVar(t, &receiveTidy, time.Hour)
	setVar(t, &receiveTry, 3*time.Second)
	setVar(t, &receiveRetry, 100*time.Millisecond)
	g := newRig(t, 0)
	p := g.hold()
	for range 5 {
		g.confirm(p, g.next(p, g.send("mail")))
	}
	p.r.dropDone()
	g.line.mute() // a question would get no answer
	within(t, time.Second, "mark", func() {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		if floor, ok := p.r.ackFloor(); !ok || floor != 5 {
			t.Errorf("floor %d, known %v; want 5", floor, ok)
		}
		p.r.seen.pruneAt, p.r.seen.pruneEvery = 2, 0
		p.r.seen.Mark(delivery.Pending{Key: "k", Mail: render.Mail{Seq: 6, At: time.Now()}})
		if n := len(p.r.seen.seqs); n != 1 {
			t.Errorf("%d in the set, want 1", n)
		}
	})
	// The consumer is deleted only once it holds the request of the loop started after the reconnect: deleted before,
	// nobody would hear of it. The cut connection's request and loop are gone first, so neither is taken for the new.
	g.reconnect(p, func() {
		untilWithin(t, 10*time.Second, "the cut request gone", func() bool {
			p.r.mu.Lock()
			ended := p.r.pull == nil
			p.r.mu.Unlock()
			return ended && g.info().NumWaiting == 0
		}, nil)
	})
	untilWithin(t, 10*time.Second, "the new request", func() bool { return g.info().NumWaiting > 0 }, nil)
	cfg := g.deleteConsumer()
	g.createConsumer(cfg)
	untilWithin(t, 15*time.Second, "the old floor forgotten", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		_, ok := p.r.ackFloor()
		return !ok
	}, nil)
}

// What is done holds no message.
func TestReceiveDoneHoldsNoMessage(t *testing.T) {
	g := newRig(t, 0)
	p := g.hold()
	subj := taddr("a").MailSubject()
	h, err := identity(t, g.f.creds["b"]).Sign(subj, []byte("twice"), tkey("b"), time.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	nc := g.f.e.ConnAs(t, g.f.creds["b"], tkey("b"))
	publishRaw(t, nc, subj, h.Encode(), "twice")
	publishRaw(t, nc, subj, h.Encode(), "twice")
	m := g.next(p, 1)
	g.nothing(p, 500*time.Millisecond) // the copy is dropped
	g.confirm(p, m)
	g.wantUnconfirmed(0)
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	if len(p.r.list) != 2 {
		t.Fatalf("%d on the list", len(p.r.list))
	}
	for seq, en := range p.r.list {
		if !en.done || en.msg != nil || en.p.Msg != nil || len(en.p.Mail.Body) != 0 {
			t.Errorf("#%d is kept: done %v, message %v", seq, en.done, en.msg != nil || en.p.Msg != nil)
		}
	}
}

// The consumer is deleted while receiving: the loop ends by itself, one line, and it is started again.
func TestReceiveConsumerDeleted(t *testing.T) {
	setVar(t, &receiveRetry, 100*time.Millisecond)
	g := newRig(t, 0)
	p := g.hold()
	g.confirm(p, g.next(p, g.send("one")))
	cfg := g.deleteConsumer()
	g.nothing(p, 1500*time.Millisecond) // many retries
	if n := strings.Count(p.log.String(), "cannot be read"); n != 1 {
		t.Fatalf("%d lines:\n%s", n, p.log)
	}
	g.createConsumer(cfg) // it delivers the confirmed mail again, which is only acknowledged
	g.confirm(p, g.next(p, g.send("two")))
	g.wantUnconfirmed(0)
}

// The consumer is made anew and the receiver does not hear of it, as when its request went to the new one: the tidying
// notes it and starts to pull again. Mail held by the program can still be confirmed.
func TestReceiveConsumerMadeAnewUnheard(t *testing.T) {
	setVar(t, &receiveTidy, 200*time.Millisecond)
	g := newRig(t, 0)
	p := g.hold()
	for range 3 {
		g.confirm(p, g.next(p, g.send("mail")))
	}
	held := g.next(p, g.send("held"))
	untilWithin(t, 10*time.Second, "a request", func() bool { return g.info().NumWaiting > 0 }, nil)
	g.line.mu.Lock()
	g.line.deaf = true
	g.line.mu.Unlock()
	cfg := g.deleteConsumer()
	untilWithin(t, 10*time.Second, "the word lost", func() bool {
		g.line.mu.Lock()
		defer g.line.mu.Unlock()
		return g.line.lost > 0
	}, nil)
	g.createConsumer(cfg)
	created := g.info().Created
	// Well before the pull loop would ask again by itself (two missed heartbeats).
	untilWithin(t, 10*time.Second, "the new consumer noted", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return p.r.created.Equal(created)
	}, nil)
	seq := g.send("after")
	after := g.next(p, seq)
	g.confirm(p, held)
	g.confirm(p, after)
	g.nothing(p, time.Second) // once; what the new consumer sends again is dropped
	g.wantUnconfirmed(0)
	untilWithin(t, 10*time.Second, "the floor and an empty list", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		floor, ok := p.r.ackFloor()
		return ok && floor == seq && len(p.r.list) == 0
	}, nil)
}

// receiverStacks are the goroutines that run or were started in receive.go or pull.go, by their number.
func receiverStacks() map[string]string {
	buf := make([]byte, 1<<22)
	found := map[string]string{}
	for _, s := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(s, "/endpoint/receive.go:") || strings.Contains(s, "/endpoint/pull.go:") {
			id, _, _ := strings.Cut(s, " [")
			found[id] = s
		}
	}
	return found
}

// Not parallel: it looks at every goroutine of the program.
func TestReceiveStopLeavesNoGoroutine(t *testing.T) {
	setVar(t, &receiveWorking, 100*time.Millisecond)
	setVar(t, &receiveTry, time.Second)
	g := newRig(t, 0)
	before := receiverStacks()
	p := g.hold()
	g.confirm(p, g.next(p, g.send("one")))
	m := g.next(p, g.send("two"))
	if len(receiverStacks()) <= len(before) {
		t.Fatal("no goroutine of the receiver is seen while it runs")
	}
	g.line.cut()
	done := make(chan error)
	go func() { done <- p.r.Confirm(context.Background(), m) }()
	time.Sleep(500 * time.Millisecond)
	p.r.Stop()
	<-done
	var left []string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		left = left[:0]
		for id, s := range receiverStacks() {
			if _, ok := before[id]; !ok {
				left = append(left, s)
			}
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d left:\n%s", len(left), strings.Join(left, "\n\n"))
		}
	}
}

// 5: the name is lost. Nothing else looks while the test acts, so the act itself must.
func TestReceiveNameLost(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	takeover := func(g *rig) program {
		g.freeName()
		q := g.open(g.line.url())
		if err := q.ep.TakeName(context.Background()); err != nil {
			g.t.Fatal(err) // g.t: the subtest's, whose goroutine this is
		}
		time.Sleep(2 * leaseConfirmFor) // the first's last look is out of date
		return q
	}
	receive := func(g *rig, q program) program {
		r, err := q.ep.StartReceiving(context.Background())
		if err != nil {
			g.t.Fatal(err)
		}
		g.t.Cleanup(r.Stop)
		q.r = r
		return q
	}

	t.Run("in Next", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		got := make(chan error)
		go func() {
			_, err := p.r.Next(ctxFor(t, 10*time.Second))
			got <- err
		}()
		time.Sleep(200 * time.Millisecond)
		q := takeover(g)
		seq := g.send("one")
		wantLost(t, "Next", <-got)
		g.next(receive(g, q), seq)
	})

	t.Run("during work", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		s1 := g.send("one")
		m := g.next(p, s1)
		q := takeover(g)
		s2 := g.send("two")
		_, err := p.r.Next(ctxFor(t, 10*time.Second))
		wantLost(t, "Next", err)
		wantLost(t, "Confirm", p.r.Confirm(ctxFor(t, time.Second), m))
		q = receive(g, q)
		got, err := q.r.Fetch(ctxFor(t, 10*time.Second), 2)
		if err != nil || len(got) != 2 || got[0].Mail.Seq != s1 || got[1].Mail.Seq != s2 {
			t.Fatalf("the second got %d, %v", len(got), err)
		}
	})

	t.Run("before Confirm", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		seq := g.send("one")
		m := g.next(p, seq)
		q := takeover(g)
		wantLost(t, "Confirm", p.r.Confirm(ctxFor(t, 5*time.Second), m))
		wantLost(t, "KeepName", p.ep.KeepName(ctxFor(t, 5*time.Second)))
		g.wantUnconfirmed(1)
		g.next(receive(g, q), seq)
	})
}

// The name is given back while StartReceiving asks the server: no Receiver is registered for it.
func TestReceiveStartedForANameGivenBack(t *testing.T) {
	g := newRig(t, 0)
	p := g.open(g.line.url())
	if err := p.ep.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	beforeRegister = p.ep.DropName
	defer func() { beforeRegister = nil }()
	r, err := p.ep.StartReceiving(context.Background())
	if err == nil || r != nil || p.ep.receiver.Load() != nil {
		t.Fatalf("a receiver started: %v", err)
	}
}

type ackSpy struct {
	jetstream.Msg
	n *atomic.Int32
}

func (a ackSpy) Ack() error { a.n.Add(1); return a.Msg.Ack() }

// A goroutine of the receiver that Stop no longer waits for does not acknowledge for a name given back.
func TestReceiveNoAckAfterDropName(t *testing.T) {
	t.Run("given back", func(t *testing.T) { noAckAfterDropName(t, false) })
	t.Run("taken again", func(t *testing.T) { noAckAfterDropName(t, true) })
}

func noAckAfterDropName(t *testing.T, again bool) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	g := newRig(t, 0)
	p := g.open(g.line.url())
	l := &stuckLog{free: make(chan struct{})}
	var freed sync.Once
	free := func() { freed.Do(func() { close(l.free) }) }
	p.ep.log.SetOutput(l)
	p = g.take(p)
	p.log = &l.logBuf // where the endpoint logs now
	t.Cleanup(free)
	subj := taddr("a").MailSubject()
	h, err := identity(t, g.f.creds["b"]).Sign(subj, []byte("twice"), tkey("b"), time.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	nc := g.f.e.ConnAs(t, g.f.creds["b"], tkey("b"))
	publishRaw(t, nc, subj, h.Encode(), "twice")
	publishRaw(t, nc, subj, h.Encode(), "twice")
	untilWithin(t, 5*time.Second, "both waiting", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return len(p.r.waiting) == 2
	}, nil)
	var acks atomic.Int32
	p.r.mu.Lock()
	p.r.waiting[1].p.Msg = ackSpy{p.r.waiting[1].msg, &acks}
	p.r.mu.Unlock()
	g.next(p, 1)
	l.blocked.Store(true)
	if _, err := p.r.Next(ctxFor(t, time.Second)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Next: %v", err)
	}
	untilWithin(t, 5*time.Second, "the line about the copy held", func() bool { return l.stuck.Load() > 0 }, nil)
	within(t, receiveStopWait+5*time.Second, "DropName", p.ep.DropName)
	if again {
		within(t, 10*time.Second, "TakeName", func() {
			if err := p.ep.TakeName(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	free()
	p.r.wg.Wait()
	if n := acks.Load(); n != 0 {
		t.Errorf("%d acknowledgements after DropName", n)
	}
	if got := p.ep.mayAck(delivery.Pending{}); got != again {
		t.Errorf("mayAck = %v, want %v", got, again)
	}
}

// letGo answers Get with what is there and only then lets its holder give the name back.
type letGo struct {
	jetstream.KeyValue
	after func()
}

func (l letGo) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	cur, err := l.KeyValue.Get(ctx, key)
	l.after()
	return cur, err
}

// A refresh reads another's lease, and that holder, which received mail, lets go before the name is taken again.
func TestReceiveNameLetGoDuringRefresh(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	g := newRig(t, 0)
	p := g.hold()
	g.confirm(p, g.next(p, g.send("one")))
	g.reconnect(p, func() {
		g.freeName()
		q := g.take(g.open(g.f.e.URL))
		g.confirm(q, g.next(q, g.send("theirs")))
		var once sync.Once
		kv := letGo{putLeaseKV(t, g.f), func() { once.Do(q.ep.Close) }}
		if err := p.ep.refreshKey(context.Background(), kv, tkey("a"), &p.ep.leaseRev); err != nil {
			t.Fatal(err)
		}
	})
	_, err := p.r.Next(ctxFor(t, 5*time.Second))
	wantLost(t, "Next", err)
}

// uncheckable is a delivery of mail that judge has to read again.
type uncheckable struct {
	jetstream.Msg
	subject string
}

func (u uncheckable) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: 7, Consumer: 1}, NumDelivered: 1}, nil
}
func (u uncheckable) Subject() string                  { return u.subject }
func (u uncheckable) Headers() nats.Header             { return nil }
func (u uncheckable) NakWithDelay(time.Duration) error { return nil }

// A check that ran out of its own time is told of; one that was called off is not.
func TestReceiveCheckTimedOutIsTold(t *testing.T) {
	g := newRig(t, 0)
	p := g.open(g.line.url())
	m := uncheckable{subject: taddr("a").MailSubject()}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	p.ep.judge(cancelled, m)
	if s := p.log.String(); strings.Contains(s, "not checked") {
		t.Fatalf("told of a check that was called off:\n%s", s)
	}
	late, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	p.ep.judge(late, m)
	if s := p.log.String(); !strings.Contains(s, "not checked, tried again") {
		t.Fatalf("nothing about the check that timed out:\n%s", s)
	}
}

// cameWithAGap has p as if the newest delivery, of the confirmed mail seq, had come and the one before it had not.
func (g *rig) cameWithAGap(p program, seq uint64) {
	g.t.Helper()
	sent := g.info().Delivered.Consumer
	p.r.mu.Lock()
	p.r.top = sent - 2
	at := p.r.list[seq].at
	p.r.mu.Unlock()
	p.r.arrive(lateDelivery{stream: seq, consumer: sent, at: at})
}

// Another received and let go, and a later delivery reaches the running pull loop before the name is found free.
func TestReceiveGapThenNameFree(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, time.Hour)
	setVar(t, &receiveTidy, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	g := newRig(t, 0)
	p := g.hold()
	g.confirm(p, g.next(p, g.send("theirs")))
	seq := g.send("later")
	g.confirm(p, g.next(p, seq))
	g.cameWithAGap(p, seq) // the server's last delivery is what arrived here: only the gap tells
	// The read made when the pull loop has ended waits for the refresh to have taken the name again.
	p.ep.live.mu.Lock()
	p.ep.live.get = func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
		for {
			cur, err := p.ep.leaseKV.Get(ctx, key)
			if err == nil || ctx.Err() != nil {
				return cur, err
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	p.ep.live.mu.Unlock()
	g.freeName()
	p.r.renewNow()
	_, err := p.r.Next(ctxFor(t, 5*time.Second))
	wantLost(t, "Next", err)
}

// A delivery lost on the way while the name was held all along does not cost the name when it is later found free.
func TestReceiveGapWhileHeld(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, 100*time.Millisecond)
	setVar(t, &receiveTidy, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	g := newRig(t, 0)
	p := g.hold()
	g.confirm(p, g.next(p, g.send("lost")))
	seq := g.send("later")
	g.confirm(p, g.next(p, seq))
	g.cameWithAGap(p, seq)
	untilWithin(t, 5*time.Second, "the gap forgotten", func() bool {
		p.r.mu.Lock()
		defer p.r.mu.Unlock()
		return p.r.gap == 0
	}, nil)
	g.freeName()
	p.r.renewNow()
	kv := putLeaseKV(t, g.f)
	untilWithin(t, 5*time.Second, "the name taken again", func() bool {
		_, err := kv.Get(context.Background(), tkey("a"))
		return err == nil && !p.ep.nameFree.Load()
	}, nil)
	g.confirm(p, g.next(p, g.send("more")))
}

// A try that sticks holds Confirm only until the name is lost or receiving stops.
func TestReceiveConfirmStuckTry(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)

	t.Run("name lost", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p, l := g.holdStuck()
		m := g.next(p, g.send("one"))
		l.blocked.Store(true)
		g.freeName()
		q := g.open(g.f.e.URL)
		if err := q.ep.TakeName(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * leaseConfirmFor) // the first's last look is out of date
		within(t, 3*time.Second, "Confirm", func() {
			wantLostHere(t, "Confirm", p.r.Confirm(ctxFor(t, 10*time.Second), m))
		})
		untilWithin(t, 5*time.Second, "the line held", func() bool { return l.stuck.Load() > 0 }, nil)
	})

	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		g := newRig(t, 0)
		p := g.hold()
		m := g.next(p, g.send("one"))
		p.ep.live.mu.Lock() // the try cannot ask whether the name is held
		var opened sync.Once
		open := func() { opened.Do(p.ep.live.mu.Unlock) }
		t.Cleanup(open)
		got := make(chan error, 1)
		go func() { got <- p.r.Confirm(ctxFor(t, 20*time.Second), m) }()
		untilWithin(t, 5*time.Second, "a try under way", func() bool {
			p.r.mu.Lock()
			defer p.r.mu.Unlock()
			return p.r.settling == 1
		}, nil)
		stopped := make(chan struct{})
		go func() { defer close(stopped); p.r.Stop() }()
		select {
		case err := <-got:
			if !errors.Is(err, errReceiverStopped) {
				t.Errorf("Confirm: %v, want %v", err, errReceiverStopped)
			}
		case <-time.After(3 * time.Second):
			t.Error("Confirm did not return after Stop")
		}
		open()
		<-stopped
	})
}

// Mail that is sent again late is taken after newer mail; Fetch gives it all in stream order.
func TestReceiveFetchInStreamOrder(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	g := newRig(t, 0)
	const n = pullMessages/2 + 10
	g.send("late")
	cons, err := g.js.Consumer(context.Background(), taddr("a").InboxStream(), g.info().Name)
	if err != nil {
		t.Fatal(err)
	}
	m, err := cons.Next()
	if err != nil {
		t.Fatal(err)
	}
	for range n {
		g.send("newer")
	}
	p := g.hold()
	g.waiting(p, n) // the late one is not answered yet, so the server does not send it again
	var got []*Received
	fetched := make(chan struct{})
	go func() {
		defer close(fetched)
		got, err = p.r.Fetch(ctxFor(t, 20*time.Second), n+1)
	}()
	untilWithin(t, 15*time.Second, "newer mail taken", func() bool { return p.r.Held() > 0 }, p.log.String)
	if e := m.Nak(); e != nil { // now it comes, after newer mail was taken
		t.Error(e)
	}
	<-fetched
	if err != nil || len(got) != n+1 {
		t.Fatalf("Fetch: %d, %v", len(got), err)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Mail.Seq <= got[i-1].Mail.Seq {
			t.Fatalf("#%d after #%d", got[i].Mail.Seq, got[i-1].Mail.Seq)
		}
	}
}
