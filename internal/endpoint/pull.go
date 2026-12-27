package endpoint

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// The inbox consumer is read with mash's own pull loop. The library's (jetstream.Consumer's Consume, Messages, Fetch)
// takes a stored message with an empty body and a Status header for a word of the server: one such mail ended the
// delivery, across restarts too, because the library neither hands the message over nor acknowledges it. A pin id in any
// mail did it as well. This loop tells the two apart by three things. It listens on a subject that nobody can guess
// (secretInbox), so what arrives comes from the server. A word of the server is sent to that subject itself; a stored
// message keeps the subject it was stored under. And the reply subject of a stored message names the stream and the
// consumer that delivered it: anybody may have the server deliver a message of another consumer to any subject.

const (
	// pullMessages is how many messages are asked for or open at most; an open one has arrived and still counts.
	pullMessages = 100
	pullExpires  = 30 * time.Second
	// pullHeartbeat is how often the server says that a request still stands. After twice that without a word the loop asks
	// anew.
	pullHeartbeat = pullExpires / 2
	// ackPrefix starts the reply subject of every message that a consumer delivers.
	ackPrefix = "$JS.ACK."
)

// inboxPull reads one consumer. The handler runs for one message at a time, in the order of delivery.
type inboxPull struct {
	nc                 *nats.Conn
	stream, consumer   string
	inbox              string // the subject the loop listens on
	expires, heartbeat time.Duration
	handle             func(jetstream.Msg) bool // true: the message stays open until Taken
	logf               func(string, ...any)
	sub                *nats.Subscription
	status             chan nats.Status
	done               chan struct{} // closed when the last message has been handled after stop, drain or the end

	mu       sync.Mutex
	asked    int // messages asked for that have not arrived
	open     int // messages that have arrived and still count
	handling bool
	timer    *time.Timer
	ended    bool
	noReply  int // requests in a row that nobody answered
}

// pullInbox starts to hand the messages of a consumer to handle, which is done with each one when it returns.
func pullInbox(nc *nats.Conn, stream, consumer string, expires, heartbeat time.Duration, handle func(jetstream.Msg),
	logf func(string, ...any)) (*inboxPull, error) {
	done := func(m jetstream.Msg) bool { handle(m); return false }
	return pullInboxOpen(nc, stream, consumer, expires, heartbeat, done, logf)
}

// pullInboxOpen is pullInbox with a handler that may keep a message open: it returns true, and Taken closes it later.
func pullInboxOpen(nc *nats.Conn, stream, consumer string, expires, heartbeat time.Duration,
	handle func(jetstream.Msg) bool, logf func(string, ...any)) (*inboxPull, error) {
	return pullInboxHolding(nc, stream, consumer, expires, heartbeat, 0, handle, logf)
}

// pullInboxHolding is pullInboxOpen for a loop that starts with open messages still counted, from an earlier loop.
func pullInboxHolding(nc *nats.Conn, stream, consumer string, expires, heartbeat time.Duration, open int,
	handle func(jetstream.Msg) bool, logf func(string, ...any)) (*inboxPull, error) {
	p := &inboxPull{open: open, nc: nc, stream: stream, consumer: consumer, inbox: secretInbox(nc), expires: expires, heartbeat: heartbeat,
		handle: handle, logf: logf, done: make(chan struct{})}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status = nc.StatusChanged(nats.CONNECTED, nats.RECONNECTING)
	sub, err := nc.Subscribe(p.inbox, p.receive)
	if err != nil {
		nc.RemoveStatusListener(p.status)
		return nil, err
	}
	p.sub = sub
	sub.SetClosedHandler(func(string) {
		p.end()
		close(p.done)
	})
	p.timer = time.AfterFunc(2*heartbeat, p.silent)
	p.askAnew()
	go p.watch()
	return p, nil
}

// Stop ends the loop. What was received and not handled is not handled any more.
func (p *inboxPull) Stop() {
	p.end()
	_ = p.sub.Unsubscribe()
}

// Drain ends the loop once everything that was received has been handled.
func (p *inboxPull) Drain() {
	p.end()
	if err := p.sub.Drain(); err != nil {
		_ = p.sub.Unsubscribe()
	}
}

// Closed is closed when the loop has ended and the handler does not run any more.
func (p *inboxPull) Closed() <-chan struct{} { return p.done }

// Taken says that n open messages do not count any more; a negative n counts that many again. It may be called from any
// goroutine, also from the handler and after the end.
func (p *inboxPull) Taken(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return
	}
	p.open = max(p.open-n, 0)
	before := p.asked
	p.refill()
	if p.asked != before && !p.handling {
		p.timer.Reset(2 * p.heartbeat)
	}
}

// full reports whether nothing is asked for and enough is open, so that the server sends nothing until Taken.
func (p *inboxPull) full() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fullLocked()
}

func (p *inboxPull) fullLocked() bool { return p.asked <= 0 && p.open >= pullMessages/2 }

// end stops the asking. It may be called more than once.
func (p *inboxPull) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return
	}
	p.ended = true
	p.timer.Stop()
	p.nc.RemoveStatusListener(p.status)
}

// receive takes one message of the subscription: a stored one for the handler, or a word of the server about a request.
func (p *inboxPull) receive(m *nats.Msg) {
	stored := strings.HasPrefix(m.Reply, ackPrefix)
	if stored && !p.ours(m) {
		return // neither handled nor acknowledged, and no answer to a request
	}
	// Handling can take as long as it needs: the time to the next heartbeat runs only while the loop waits.
	p.mu.Lock()
	p.timer.Stop()
	if stored {
		// Counted as open before the handler runs, so that a request made meanwhile leaves room for it.
		p.asked--
		p.open++
		p.handling = true
	}
	p.mu.Unlock()
	kept := stored && p.handle(storedMsg{m})
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handling = false
	if p.ended {
		return
	}
	if stored {
		if !kept {
			p.open--
		}
		p.noReply = 0
	} else if err := p.heard(m); err != nil {
		p.logf("the inbox cannot be read any more: %v; no mail arrives until the session starts again", err)
		p.ended = true
		p.nc.RemoveStatusListener(p.status)
		_ = p.sub.Unsubscribe()
		return
	}
	p.refill()
	p.timer.Reset(2 * p.heartbeat)
}

// refill asks for more when less than half is asked for or open. The caller holds mu.
func (p *inboxPull) refill() {
	if p.asked+p.open < pullMessages/2 {
		p.ask(pullMessages - max(p.asked, 0) - p.open)
	}
}

// ours reports whether the server delivered m from the consumer this loop reads.
func (p *inboxPull) ours(m *nats.Msg) bool {
	md, err := m.Metadata()
	return err == nil && md.Stream == p.stream && md.Consumer == p.consumer && m.Subject != p.inbox
}

// heard takes a word of the server. Its error is one that no further request can mend. The caller holds mu.
func (p *inboxPull) heard(m *nats.Msg) error {
	status, text := m.Header.Get("Status"), m.Header.Get("Description")
	is := func(s string) bool { return strings.Contains(strings.ToLower(text), s) }
	if status == "503" {
		// Nobody answers for the consumer: it is gone, or the server is starting. The next request goes out when the
		// heartbeats are missed, not now. Once is no news.
		if p.noReply++; p.noReply == 2 {
			p.logf("the server does not answer for the inbox: tried again every %s", 2*p.heartbeat)
		}
		return nil
	}
	p.noReply = 0
	switch {
	case status == "400", status == "409" && is("consumer deleted"):
		return fmt.Errorf("the server says %s %.200q", status, text)
	case status == "408", status == "409" && is("batch completed"):
		// The request has ended, with this many messages not sent.
		if n, err := strconv.ParseUint(m.Header.Get("Nats-Pending-Messages"), 10, 31); err == nil {
			p.asked = max(p.asked-int(n), 0)
		}
	case status == "409" && is("leadership change"):
		p.asked = 0
	}
	return nil // a heartbeat, or a word that the missing heartbeats will answer
}

// silent asks anew when the heartbeats were missed.
func (p *inboxPull) silent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	// With nothing asked for and enough open, the server has no request to send heartbeats for: that is no fault, and Taken
	// starts the asking and the timer again.
	if p.ended || p.fullLocked() {
		return
	}
	p.askAnew()
	p.timer.Reset(2 * p.heartbeat)
}

// watch asks anew after each reconnect: the server forgot the requests of the old connection. It ends with the listener.
func (p *inboxPull) watch() {
	for s := range p.status {
		p.mu.Lock()
		switch {
		case p.ended:
		case s == nats.CONNECTED:
			p.askAnew()
			p.timer.Reset(2 * p.heartbeat)
		default:
			p.timer.Stop()
		}
		p.mu.Unlock()
	}
}

// askAnew counts on nothing that was asked for before. What is open stays counted. The caller holds mu.
// Messages of the old request that are still on their way make asked too low, so that for a moment a little more than
// pullMessages can be under way.
func (p *inboxPull) askAnew() {
	p.asked = 0
	p.ask(pullMessages - p.open)
}

// ask asks the server for n more messages. The caller holds mu. Without a connection it does nothing: the next one asks
// anew. A request that cannot be sent is made up for when the heartbeats are missed.
func (p *inboxPull) ask(n int) {
	if n <= 0 || !p.nc.IsConnected() {
		return
	}
	body, _ := json.Marshal(struct {
		Expires   time.Duration `json:"expires"`
		Batch     int           `json:"batch"`
		Heartbeat time.Duration `json:"idle_heartbeat"`
	}{p.expires, n, p.heartbeat})
	_ = p.nc.PublishRequest("$JS.API.CONSUMER.MSG.NEXT."+p.stream+"."+p.consumer, p.inbox, body)
	p.asked += n
}

// storedMsg is a delivered message as a jetstream.Msg, which the library makes only in its own loops.
type storedMsg struct{ m *nats.Msg }

func (s storedMsg) Metadata() (*jetstream.MsgMetadata, error) {
	md, err := s.m.Metadata()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", jetstream.ErrNotJSMessage, err)
	}
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Consumer: md.Sequence.Consumer, Stream: md.Sequence.Stream},
		NumDelivered: md.NumDelivered, NumPending: md.NumPending, Timestamp: md.Timestamp, Stream: md.Stream,
		Consumer: md.Consumer, Domain: md.Domain}, nil
}

func (s storedMsg) Data() []byte                        { return s.m.Data }
func (s storedMsg) Headers() nats.Header                { return s.m.Header }
func (s storedMsg) Subject() string                     { return s.m.Subject }
func (s storedMsg) Reply() string                       { return s.m.Reply }
func (s storedMsg) Ack() error                          { return s.m.Ack() }
func (s storedMsg) DoubleAck(ctx context.Context) error { return s.m.AckSync(nats.Context(ctx)) }
func (s storedMsg) Nak() error                          { return s.m.Nak() }
func (s storedMsg) NakWithDelay(d time.Duration) error  { return s.m.NakWithDelay(d) }
func (s storedMsg) InProgress() error                   { return s.m.InProgress() }
func (s storedMsg) Term() error                         { return s.m.Term() }
func (s storedMsg) TermWithReason(string) error         { return s.m.Term() }
