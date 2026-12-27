package endpoint

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/credswap"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// A Receiver hands the inbox to a program that holds the endpoint's name. The mail is judged as serve judges it (judge)
// and kept on a list until the program confirms it; meanwhile the server is told that it is still worked on. Nothing is
// acknowledged, extended or handed out unless the name is confirmed held just then.

var (
	// receiveWorking is how often the server is told of each unconfirmed mail that it is still worked on.
	receiveWorking = 10 * time.Second
	// receiveTry bounds one try of a confirm, one judging and one question to the server.
	receiveTry = 3 * time.Second
	// receiveRetry is how often a pull loop that is not running is tried again.
	receiveRetry = 2 * time.Second
	// receiveTidy is how often the confirmed mail that the server cannot send again is taken off the list.
	receiveTidy = time.Minute
)

const (
	// receivePoll is how soon a waiting call looks again when the name could not be confirmed, and Confirm tries again.
	receivePoll = 200 * time.Millisecond
	// receiveStopWait bounds Stop's waits, all together, as consume's stop bounds its own.
	receiveStopWait = 5 * time.Second
	// unreadWaitDeliveries is the last delivery after which the second try is near enough (4 s) for Fetch to wait.
	unreadWaitDeliveries = 3
)

var (
	errReceiverStopped = errors.New("mash: receiving has stopped")
	errNameNotHeld     = errors.New("mash: the name is not confirmed held")
)

// Received is one mail handed to a program, with what is needed to keep the signed mail as evidence.
type Received struct {
	Mail      render.Mail // Mail.Body is the body as stored, which the signature covers
	Nonce     string      // the sender's; "" when no signature was checked
	Subject   string      // the subject the mail was stored under
	Sender    string      // the Agent-Sender header value
	PublicKey string      // the key the signature was checked against; "" when none was

	r  *Receiver
	en *receiveEntry
}

// receiveEntry is one stream sequence on the list. It waits, is with the program, or is done: confirmed, or dropped as
// a copy. A done one holds no message.
type receiveEntry struct {
	msg  jetstream.Msg    // the newest delivery, until done
	p    delivery.Pending // the mail, until done
	at   time.Time        // when the stream stored it
	done bool
	// after is, for a done one, the consumer sequence by which every delivery of it has arrived; 0: not known.
	after uint64
	// unnoted is set, for a done one, while it is a copy whose drop is not noted: no delivery of it is confirmed.
	// dropping: a try to note it is under way. tries counts those that failed.
	unnoted  *delivery.Pending
	dropping bool
	tries    uint64
}

// Receiver hands the mail of an endpoint that holds its name to a program. Its methods may be called from several
// goroutines.
type Receiver struct {
	e      *Endpoint
	stream string
	cons   jetstream.Consumer
	loss   *leaseLoss
	renew  chan<- struct{}
	ctx    context.Context // ends with Stop
	cancel context.CancelFunc
	freed  chan struct{} // the name was found free
	remade chan struct{} // a delivery showed that the stream was made anew
	quit   chan struct{}
	exited chan struct{} // closed when run has returned
	wg     sync.WaitGroup
	stop   sync.Once
	told   atomic.Bool // that the consumer cannot be read was logged
	// identity is that of the stream received from (streamIdentity).
	identity string

	// Read once at the start, so that tests may change the package variables.
	working, try, retry, tidy time.Duration

	mu      sync.Mutex
	err     error // why the receiver has ended
	list    map[uint64]*receiveEntry
	waiting []*receiveEntry // not taken yet, oldest first
	open    int             // entries not done
	// aside is the stream sequences judged, or not checked and not waited for, and not acknowledged, so handed back or
	// left alone: the server still counts them and nothing on the list stands for them.
	aside map[uint64]bool
	// unchecked is the stream sequences that one try here could not check and Fetch waits for. After a second such try
	// they are aside.
	unchecked map[uint64]bool
	// renewals is the stream sequences of credential deliveries that arrived and were not acknowledged, or that a look
	// could not install yet, and that no look has settled: the cursor passes them, so each is read by itself.
	renewals map[uint64]bool
	seen     *seenSet
	changed  chan struct{} // closed and made anew at each change that a waiting call looks for
	pull     *inboxPull    // written by run, and by Stop once run has returned
	ending   bool          // pull was told to end
	// judged rises when a mail that judge looked at comes to be open or aside from being neither.
	judged int
	// settled rises when a mail has left the server's count of unconfirmed mail, or may have. settling is the number of
	// confirmTry under way. Fetch trusts no count taken meanwhile.
	settled, settling int
	// top is the highest consumer sequence delivered to this receiver, of the consumer made at created.
	top     uint64
	created time.Time
	floor   uint64 // that consumer's ack floor (stream sequence) when last asked; 0: not known
	gap     uint64 // consumer sequence of the newest delivery that skipped one, not yet known to be ours; 0: none
	limit   int    // the consumer's MaxAckPending, as last read; 0 or less: none
	first   uint64 // the mailbox's oldest sequence, as last read; 0: not read
	looked  uint64 // how far lookForCredential has read
	looking bool   // one look is under way
}

// beforeRegister runs between StartReceiving's question to the server and the registering of the Receiver (tests).
var beforeRegister func()

// fetchCounted runs between what Fetch counts and its question to the server (tests).
var fetchCounted func()

// StartReceiving starts to receive the mail of the name the endpoint holds. There is one Receiver for each time the
// name is taken. Stop it before DropName or Close. One still being started when those are called fails.
func (e *Endpoint) StartReceiving(ctx context.Context) (*Receiver, error) {
	notHeld := fmt.Errorf("mash: %s does not hold its name; it cannot receive", e.Display())
	e.receiveMu.Lock()
	lease, renew := e.receivable, e.renew
	e.receiveMu.Unlock()
	if lease == nil || e.leaseGone.Load() {
		return nil, notHeld
	}
	stream := e.ident.InboxStream()
	st, err := e.js.Stream(ctx, stream) // a mailbox made anew between the two reads is not noticed: #3210
	if err != nil {
		return nil, fmt.Errorf("mash: inbox stream: %w", err)
	}
	cons, err := e.js.Consumer(ctx, stream, store.Consumer)
	if err != nil {
		return nil, fmt.Errorf("mash: inbox consumer: %w", err)
	}
	ci := cons.CachedInfo()
	r := &Receiver{e: e, stream: stream, cons: cons, loss: lease, renew: renew,
		freed: make(chan struct{}, 1), remade: make(chan struct{}, 1), identity: streamIdentity(st.CachedInfo()),
		quit: make(chan struct{}), exited: make(chan struct{}),
		working: receiveWorking, try: receiveTry, retry: receiveRetry, tidy: receiveTidy,
		list: map[uint64]*receiveEntry{}, aside: map[uint64]bool{}, unchecked: map[uint64]bool{},
		renewals: map[uint64]bool{},
		changed:  make(chan struct{}),
		seen:     newSeenSet(e.dupWindow()),
		top:      ci.Delivered.Consumer, created: ci.Created, limit: ci.Config.MaxAckPending}
	r.seen.ackFloors = map[string]func() (uint64, bool){"": r.ackFloor}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	if beforeRegister != nil {
		beforeRegister()
	}
	e.receiveMu.Lock()
	defer e.receiveMu.Unlock()
	if e.receivable != lease {
		r.cancel()
		return nil, notHeld
	}
	if !e.receiver.CompareAndSwap(nil, r) {
		r.cancel()
		return nil, fmt.Errorf("mash: %s already receives", e.Display())
	}
	go r.run()
	return r, nil
}

// ackFloor is the consumer's ack floor as dropDone last read it. The seen set asks under mu: nothing is sent here.
func (r *Receiver) ackFloor() (uint64, bool) { return r.floor, r.floor > 0 }

// markNameFree is called when a refresh finds the lease named key gone, before it takes it again.
func (e *Endpoint) markNameFree(key string) {
	r := e.receiver.Load()
	if r == nil || key != e.key {
		return
	}
	e.nameFree.Store(true)
	select {
	case r.freed <- struct{}{}:
	default:
	}
}

// run starts and ends the pull loop as the connection and the name allow, and says that mail is still worked on.
func (r *Receiver) run() {
	defer close(r.exited)
	nc := r.e.nc
	status := nc.StatusChanged(nats.CONNECTED, nats.RECONNECTING)
	defer nc.RemoveStatusListener(status)
	work, retry, tidy := time.NewTicker(r.working), time.NewTicker(r.retry), time.NewTicker(r.tidy)
	defer work.Stop()
	defer retry.Stop()
	defer tidy.Stop()
	r.step()
	for {
		var closed <-chan struct{}
		if r.pull != nil {
			closed = r.pull.Closed()
		}
		select {
		case <-r.quit:
			r.endPull() // here: the loop is run's, also when Stop no longer waits
			return
		case <-r.loss.done: // everything open is given back at once
			r.finish(r.loss.err)
			r.endPull()
			ctx, cancel := context.WithTimeout(context.Background(), receiveStopWait)
			r.awaitPull(ctx)
			cancel()
			r.giveBack()
			return
		case s, ok := <-status:
			switch {
			case !ok:
				status = nil
			case s == nats.CONNECTED: // the name is read again, and renewed at once
				r.e.live.mu.Lock()
				r.e.live.res = 0
				r.e.live.mu.Unlock()
				r.renewNow()
				r.step()
			default:
				r.endPull()
			}
		case <-r.freed:
			r.endPull()
		case <-r.remade:
			r.endPull() // first: what giveUp hands back is not pulled again
			r.giveUp()
		case <-closed:
			ended := r.ending
			r.mu.Lock()
			r.pull, r.ending = nil, false
			r.mu.Unlock()
			if ended {
				r.step()
			} else {
				r.tellUnreadable() // it ended by itself: tried again at the next tick
			}
		case <-retry.C:
			r.step()
		case <-work.C:
			r.stillWorking()
		case <-tidy.C:
			r.dropDone()
			r.lookForCredential()
		}
	}
}

func (r *Receiver) renewNow() {
	select {
	case r.renew <- struct{}{}:
	default:
	}
}

// tellUnreadable never waits for the log: the pull loop calls it with its lock held.
func (r *Receiver) tellUnreadable() {
	if !r.told.Swap(true) {
		go r.e.log.Printf("the inbox cannot be read; tried again until it can")
	}
}

// tellGone tells of a mailbox that is not there; any other failure is tried again without a word.
func (r *Receiver) tellGone(err error) {
	if errors.Is(err, jetstream.ErrConsumerNotFound) || errors.Is(err, jetstream.ErrStreamNotFound) {
		r.tellUnreadable()
	}
}

// step starts the pull loop when there is none and the name is ours. After the name was free it first looks whether
// anybody else was delivered mail meanwhile: then the name is lost.
func (r *Receiver) step() {
	e := r.e
	if !e.nc.IsConnected() || e.leaseGone.Load() {
		return
	}
	if r.pull != nil {
		if e.nameFree.Load() {
			r.endPull()
		} else {
			r.forgetGap()
		}
		return
	}
	_, _, lose := e.heldLease()
	if e.readKey(e.key, lose) != verdictHeld {
		r.renewNow()
		return
	}
	free := e.nameFree.Load() // after the read: it is set before the name is taken again
	ctx, cancel := context.WithTimeout(r.ctx, r.try)
	defer cancel()
	ci, err := r.cons.Info(ctx)
	if err != nil {
		r.tellGone(err)
		return
	}
	// The name may have run out just after it was read, and Info may then count another's deliveries.
	if !free && (e.readKey(e.key, lose) != verdictHeld || e.nameFree.Load()) {
		return
	}
	r.mu.Lock()
	anew := !ci.Created.Equal(r.created)
	r.mu.Unlock()
	if anew { // the stream too? Its sequences would start again, and new mail pass for mail that is done.
		st, err := e.js.Stream(ctx, r.stream)
		if err != nil {
			r.tellGone(err)
			return // nothing is noted: the next tick asks again
		}
		if streamIdentity(st.CachedInfo()) != r.identity {
			r.giveUp()
			return
		}
	}
	r.mu.Lock()
	differs := anew || ci.Delivered.Consumer != r.top || r.gap != 0
	if !free {
		// Held since the last look: whatever was delivered and did not arrive was not another's.
		r.created, r.top, r.gap, r.limit = ci.Created, ci.Delivered.Consumer, 0, ci.Config.MaxAckPending
		if anew {
			r.floor = 0
			for _, en := range r.list {
				en.after = 0 // it counted the old consumer's deliveries
			}
		}
	}
	r.mu.Unlock()
	if free {
		if differs {
			r.giveUp()
			return
		}
		e.nameFree.Store(false)
	}
	if err := r.startPull(); err != nil {
		e.log.Printf("receiving from the inbox: %v", err)
	}
}

// forgetGap forgets a gap in the deliveries while the name is still ours and was not found free: what did not arrive
// here was then not another's.
func (r *Receiver) forgetGap() {
	e := r.e
	r.mu.Lock()
	gap := r.gap
	r.mu.Unlock()
	if gap == 0 {
		return
	}
	_, _, lose := e.heldLease()
	if e.readKey(e.key, lose) != verdictHeld {
		r.renewNow()
		return
	}
	if e.nameFree.Load() { // after the read, as in step
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gap == gap {
		r.gap = 0
	}
}

// startPull starts the pull loop, unless the receiver has ended.
func (r *Receiver) startPull() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failedLocked() != nil {
		return nil
	}
	logf := func(string, ...any) { r.tellUnreadable() }
	p, err := pullInboxHolding(r.e.nc, r.stream, store.Consumer, pullExpires, pullHeartbeat, len(r.waiting),
		r.arrive, logf)
	if err != nil {
		return err
	}
	r.pull = p
	return nil
}

// giveUp ends a name that somebody else may have used: the open mail is handed back and the name given back, so that it
// can be taken again at once, and then the loss goes the usual way.
// It may run on after Stop stopped waiting for it: it ends only the lease r was started for, never one taken since.
func (r *Receiver) giveUp() {
	e := r.e
	// First, so that no Confirm goes out while or after the mail is handed back: its number may be another mail's.
	r.finish(&LeaseLostError{Key: e.key})
	r.awaitSettling() // a try under way may still acknowledge
	r.giveBack()
	cancel, done, lose, ok := r.startedFor()
	if !ok {
		return
	}
	cancel() // no refresh may take the name again
	select {
	case <-done:
	case <-time.After(leaseStopWait):
	}
	still := func() bool {
		_, _, _, ok := r.startedFor()
		return ok
	}
	if !still() {
		return
	}
	e.dropOwnLease(still)
	lose(&LeaseLostError{Key: e.key}) // counts for nothing if that lease was given up meanwhile
}

// awaitSettling waits until no confirmTry is under way, and ackTimeout in all at most. Tries run by themselves, never
// on a goroutine that gives up.
func (r *Receiver) awaitSettling() {
	limit := time.After(ackTimeout)
	for {
		r.mu.Lock()
		n, changed := r.settling, r.changed
		r.mu.Unlock()
		if n == 0 {
			return
		}
		select {
		case <-changed:
		case <-limit:
			return
		}
	}
}

// startedFor is what ends the lease r was started for. ok is false once that lease is being given up (stopLease).
func (r *Receiver) startedFor() (cancel context.CancelFunc, done chan struct{}, lose func(error), ok bool) {
	e := r.e
	e.receiveMu.Lock()
	defer e.receiveMu.Unlock()
	if e.receivable != r.loss {
		return nil, nil, nil, false
	}
	e.confirmMu.Lock()
	defer e.confirmMu.Unlock()
	return e.leaseCancel, e.leaseDone, e.loseOwn, true
}

// endPull tells the pull loop to end. What it has received is still handled.
func (r *Receiver) endPull() {
	p := r.pull
	if p == nil || r.ending {
		return
	}
	connected := r.e.nc.IsConnected()
	r.mu.Lock()
	r.ending = true
	// Stop waits for wg: nothing is added once it has cancelled ctx.
	wait := !connected && r.ctx.Err() == nil
	if wait {
		r.wg.Add(1)
	}
	r.mu.Unlock()
	if connected {
		p.Drain()
		return
	}
	if !wait {
		p.Stop()
		return
	}
	// Drain waits for the server, which is not there: the loop ends here once nothing received is left to handle.
	p.end()
	go func() {
		defer r.wg.Done()
		for {
			if n, _, err := p.sub.Pending(); err != nil || n == 0 || r.ctx.Err() != nil {
				p.Stop()
				return
			}
			time.Sleep(receivePoll)
		}
	}()
}

func (r *Receiver) awaitPull(ctx context.Context) {
	if r.pull == nil {
		return
	}
	select {
	case <-r.pull.Closed():
	case <-ctx.Done():
	}
}

// finish makes err the receiver's end, unless it has one.
func (r *Receiver) finish(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		r.err = err
	}
	r.changedLocked()
}

// giveBack hands every unconfirmed mail back to the server, oldest first, and forgets it.
func (r *Receiver) giveBack() {
	r.mu.Lock()
	var seqs []uint64
	for seq, en := range r.list {
		if !en.done {
			seqs = append(seqs, seq)
		}
	}
	slices.Sort(seqs)
	msgs := make([]jetstream.Msg, 0, len(seqs))
	for _, seq := range seqs {
		msgs = append(msgs, r.list[seq].msg)
		delete(r.list, seq)
	}
	r.waiting, r.open = nil, 0
	r.mu.Unlock()
	for _, m := range msgs {
		_ = m.Nak()
	}
	if len(msgs) > 0 && r.e.nc.IsConnected() {
		ctx, cancel := context.WithTimeout(context.Background(), ackTimeout)
		defer cancel()
		_ = r.e.nc.FlushWithContext(ctx)
	}
}

// Stop ends receiving and gives the unconfirmed mail back. It may be called more than once. Call it before the name is
// given back, so that the next holder gets the mail at once.
func (r *Receiver) Stop() {
	r.stop.Do(func() {
		r.finish(errReceiverStopped)
		r.cancel()
		close(r.quit)
		// run or a try may be stuck in a log line that blocks: they are not waited for without limit.
		ctx, cancel := context.WithTimeout(context.Background(), receiveStopWait)
		defer cancel()
		select {
		case <-r.exited:
			r.awaitPull(ctx) // only now is pull no longer run's
		case <-ctx.Done():
		}
		r.giveBack()
		done := make(chan struct{})
		go func() {
			r.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}
	})
}

// judgedMsg is a delivery while it is judged: it notes whether judge takes it off the server's count.
type judgedMsg struct {
	jetstream.Msg
	r            *Receiver
	seq          uint64 // 0: not known
	aside, acked bool   // it was aside before the acknowledgement; the acknowledgement was sent
}

// ack acknowledges as ackDone does: only while the receiver has not ended and its lease is the one held. Else the mail
// is handed back. It takes the mail out of aside before the server can have the acknowledgement, so that no count of
// the server's that lacks it is compared with one here that has it.
func (m *judgedMsg) ack(send func() error) error {
	if !m.r.current() {
		_ = m.Msg.Nak()
		return errReceiverStopped
	}
	m.r.mu.Lock()
	if m.r.aside[m.seq] {
		delete(m.r.aside, m.seq)
		m.aside = true
		m.r.settled++
	}
	m.r.mu.Unlock()
	err := send()
	m.acked = err == nil
	return err
}

func (m *judgedMsg) Ack() error  { return m.ack(m.Msg.Ack) }
func (m *judgedMsg) Term() error { return m.ack(m.Msg.Term) }

func (m *judgedMsg) DoubleAck(ctx context.Context) error {
	return m.ack(func() error { return m.Msg.DoubleAck(ctx) })
}

func (m *judgedMsg) TermWithReason(why string) error {
	return m.ack(func() error { return m.Msg.TermWithReason(why) })
}

// arrive is the handler of the pull loop: true when the mail is now on the list, waiting.
func (r *Receiver) arrive(m jetstream.Msg) bool {
	e := r.e
	jm := &judgedMsg{Msg: m, r: r}
	var delivered uint64
	if meta, err := m.Metadata(); err == nil {
		jm.seq, delivered = meta.Sequence.Stream, meta.NumDelivered
		r.told.Store(false)
		r.mu.Lock()
		if meta.Sequence.Consumer > r.top+1 {
			r.gap = meta.Sequence.Consumer
		}
		r.top = max(r.top, meta.Sequence.Consumer) // counted before judging
		if r.err != nil {
			r.mu.Unlock()
			_ = m.Nak()
			return false
		}
		if en := r.list[meta.Sequence.Stream]; en != nil {
			if !meta.Timestamp.Equal(en.at) { // the stream was made anew: another mail has this sequence now
				r.err = &LeaseLostError{Key: e.key} // at once: nothing is taken or confirmed any more
				r.changedLocked()
				r.mu.Unlock()
				_ = m.Nak()
				select { // giveUp waits, so not here: run does it
				case r.remade <- struct{}{}:
				default:
				}
				return false
			}
			done := en.done
			switch {
			case !done:
				en.msg = m
			case en.unnoted != nil:
				done = false // a copy that is not to be confirmed yet
				if !en.dropping {
					p := *en.unnoted
					p.Msg = m
					r.dropCopyLocked(en, p)
				}
			}
			r.mu.Unlock()
			if done {
				r.ackDone(delivery.Pending{}, m)
			}
			return false
		}
		r.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(r.ctx, r.try)
	defer cancel()
	p, checked, ok := e.judge(ctx, jm)
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.changedLocked()
	if !ok {
		r.settled++ // judge may have acknowledged it
		// Not acknowledged, the server still has it. One that could not be checked is waited for once, and only if the
		// second try is near: else, and after that try, it is aside, and the server goes on sending it.
		if !jm.acked && len(m.Headers().Values(CredentialHeader)) > 0 {
			r.renewals[jm.seq] = true
		}
		switch {
		case jm.acked:
			delete(r.unchecked, jm.seq)
			delete(r.renewals, jm.seq)
		case checked || jm.aside || r.aside[jm.seq] || r.unchecked[jm.seq] || delivered > unreadWaitDeliveries:
			if !jm.aside && !r.aside[jm.seq] {
				r.judged++
			}
			r.aside[jm.seq] = true
			delete(r.unchecked, jm.seq)
		default:
			r.unchecked[jm.seq] = true
		}
		return false
	}
	p.Msg = m // not jm, which is for the judging only
	delete(r.unchecked, p.Mail.Seq)
	if r.aside[p.Mail.Seq] {
		delete(r.aside, p.Mail.Seq) // counted already
	} else {
		r.judged++
	}
	if r.err != nil {
		_ = m.Nak()
		return false
	}
	en := &receiveEntry{msg: m, p: p, at: p.Mail.At}
	r.list[p.Mail.Seq] = en
	r.waitLocked(en)
	r.open++
	return true
}

func (r *Receiver) changedLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// failedLocked is why the receiver has ended, nil while it has not. A loss of the name is told as soon as it is known.
func (r *Receiver) failedLocked() error {
	if r.err != nil {
		return r.err
	}
	select {
	case <-r.loss.done:
		return r.loss.err
	default:
		return nil
	}
}

// nameHeld is whether the name is confirmed held, waited for only while ctx lasts: the check may stick in a log line.
func (r *Receiver) nameHeld(ctx context.Context) bool {
	r.mu.Lock()
	if r.failedLocked() != nil {
		r.mu.Unlock()
		return false
	}
	r.wg.Add(1)
	r.mu.Unlock()
	answer := make(chan bool, 1)
	go func() {
		defer r.wg.Done()
		answer <- r.e.verdict() == verdictHeld
	}()
	select {
	case held := <-answer:
		return held
	case <-r.loss.done:
	case <-r.ctx.Done():
	case <-ctx.Done():
		// Mail that waits is still taken when ctx has just ended: the check is given its own time.
		select {
		case held := <-answer:
			return held
		case <-time.After(2 * leaseConfirmTimeout):
		}
	}
	return false
}

// ackDone acknowledges a delivery of mail that is done with, unless r has ended or its lease is no longer the one held.
func (r *Receiver) ackDone(p delivery.Pending, m interface{ Ack() error }) {
	if r.e.mayAck(p) && r.current() {
		_ = m.Ack()
	}
}

// current is whether r has not ended and the lease it was started for is the one held. Not to be called under mu.
func (r *Receiver) current() bool {
	r.mu.Lock()
	ended := r.failedLocked() != nil
	r.mu.Unlock()
	_, _, _, ok := r.startedFor()
	return ok && !ended
}

// takeableLocked is whether mail waits and the program has fewer than the server leaves unconfirmed at most. More can
// arrive when the mailbox dropped one that is unconfirmed.
func (r *Receiver) takeableLocked() bool {
	return len(r.waiting) > 0 && !r.holdsLimitLocked()
}

// holdsLimitLocked is whether the program has as many as the server leaves unconfirmed at most.
func (r *Receiver) holdsLimitLocked() bool { return r.limit > 0 && r.open-len(r.waiting) >= r.limit }

// Held is how many mails are with the program: taken and not confirmed (tests).
func (r *Receiver) Held() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open - len(r.waiting)
}

// take hands out the oldest waiting mail. With none it is nil; blocked: mail waits, but the name is not confirmed held.
func (r *Receiver) take(ctx context.Context) (m *Received, blocked bool, err error) {
	for {
		r.mu.Lock()
		err, takeable := r.failedLocked(), r.takeableLocked()
		r.mu.Unlock()
		if err != nil || !takeable {
			return nil, false, err
		}
		if !r.nameHeld(ctx) {
			return nil, true, nil // a loss is told at the next look
		}
		r.mu.Lock()
		if r.failedLocked() != nil || !r.takeableLocked() {
			r.mu.Unlock()
			continue
		}
		en := r.waiting[0]
		r.waiting = r.waiting[1:]
		if r.pull != nil {
			r.pull.Taken(1)
		}
		p := en.p
		if r.seen.dup(p) { // the first is with the program or confirmed by it
			r.seen.leave(p)
			en.done, en.msg, en.p = true, nil, delivery.Pending{}
			r.open--
			r.settled++
			if !r.e.noRecords {
				en.unnoted = &delivery.Pending{Mail: render.Mail{Seq: p.Mail.Seq, From: p.Mail.From}}
			}
			r.dropCopyLocked(en, p)
			r.mu.Unlock()
			continue
		}
		r.seen.Mark(p)
		m = &Received{Mail: p.Mail, Subject: en.msg.Subject(), Sender: en.msg.Headers().Get(sap.HeaderName), r: r, en: en}
		if user, nonce, ok := strings.Cut(p.Key, "\x00"); ok {
			m.PublicKey, m.Nonce = user, nonce
		}
		r.mu.Unlock()
		return m, false, nil
	}
}

// dropCopyLocked drops the copy p beside the caller, who does not wait for a log that blocks: the log line first, then
// the ack. A copy whose drop cannot be noted is handed back, to be tried again, and is aside until then.
// If the program starts again before it is noted, the copy is handed out: twice rather than never, as serve does it.
func (r *Receiver) dropCopyLocked(en *receiveEntry, p delivery.Pending) {
	en.dropping = true
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		err := r.e.Drop(p.Mail.Seq, p.Mail.From, "a copy of a message already handed out")
		r.mu.Lock()
		en.dropping = false
		if err != nil {
			r.aside[p.Mail.Seq] = true // the server still counts it
			en.tries++
			wait := unreadRetryDelay(en.tries)
			r.changedLocked()
			r.mu.Unlock()
			_ = p.Msg.NakWithDelay(wait)
			return
		}
		en.unnoted = nil
		if r.aside[p.Mail.Seq] {
			delete(r.aside, p.Mail.Seq) // before the server can have the ack, as in judgedMsg.ack
			r.settled++
			r.changedLocked()
		}
		r.mu.Unlock()
		r.ackDone(p, p.Msg)
	}()
}

// Next waits for mail and takes the oldest. It returns ctx's error when ctx ends, and the receiver's when it has ended.
func (r *Receiver) Next(ctx context.Context) (*Received, error) {
	for {
		r.mu.Lock()
		changed, err := r.changed, r.failedLocked()
		r.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m, blocked, err := r.take(ctx)
		if m != nil || err != nil {
			return m, err
		}
		var again <-chan time.Time
		if blocked {
			again = time.After(receivePoll)
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-r.loss.done:
		case <-again:
		}
	}
}

// Gave reports whether m is mail that r handed out.
func (r *Receiver) Gave(m *Received) bool { return m != nil && m.r == r }

// PutBack is for mail that was taken and never reached the program: it waits again, in stream order, and is not taken
// for a copy of itself. After the receiver has ended it does nothing: the mail is given back to the server then.
func (r *Receiver) PutBack(m *Received) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.Gave(m) || m.en.done || r.failedLocked() != nil || slices.Contains(r.waiting, m.en) {
		return
	}
	r.seen.Forget(m.en.p)
	r.waitLocked(m.en)
	if r.pull != nil {
		r.pull.Taken(-1) // it counts as open again; a later loop counts what waits when it starts
	}
	r.changedLocked()
}

// waitLocked puts en among the waiting mail, oldest first.
func (r *Receiver) waitLocked(en *receiveEntry) {
	i, _ := slices.BinarySearchFunc(r.waiting, en.p.Mail.Seq,
		func(w *receiveEntry, seq uint64) int { return cmp.Compare(w.p.Mail.Seq, seq) })
	r.waiting = slices.Insert(r.waiting, i, en)
}

// Fetch takes up to max of the mail that waits when it is called, oldest first within one call: a mail that is being
// sent again can come in a later call than a newer one. It returns none when nothing waits, when the server sends no
// more until a mail is confirmed, or when the program holds as many as the server leaves unconfirmed. A mail stored
// just before the call can be missed, and a later call brings it. A mail that cannot be checked, because its sender
// cannot be looked up or it cannot be read back, is left out (Fetch waits for its second try if that is near): it is
// tried again by itself, the log names it (one line a minute for each sender), and it comes with a later call once it
// can be checked. An error means that no mail was taken. Once the receiver has ended it is that error, also after some
// were taken: the server has those again. The end of ctx alone leaves them.
func (r *Receiver) Fetch(ctx context.Context, max int) ([]*Received, error) {
	r.mu.Lock()
	err := r.failedLocked()
	r.mu.Unlock()
	if err != nil || max <= 0 {
		return nil, err
	}
	// The server's count of unconfirmed mail and what was open or aside, and judged, here just before it was asked: of
	// use only when settled did not rise meanwhile. A confirm that timed out and the server processes later can still
	// go unseen.
	var (
		counted                   bool
		unconfirmed, open, judged int
	)
	ask := func() error {
		r.mu.Lock()
		o, j, settled, settling := r.open+len(r.aside), r.judged, r.settled, r.settling
		here := slices.Collect(maps.Keys(r.aside))
		for seq, en := range r.list {
			if !en.done {
				here = append(here, seq)
			}
		}
		r.mu.Unlock()
		if fetchCounted != nil {
			fetchCounted()
		}
		ictx, cancel := context.WithTimeout(ctx, r.try)
		defer cancel()
		ci, err := r.cons.Info(ictx)
		if err != nil {
			return err
		}
		// What the mailbox has dropped is not in the server's count, so not here either. Asked after that count: a drop
		// in between only makes Fetch look again.
		if o > 0 {
			st, err := r.e.js.Stream(ictx, r.stream)
			if err != nil {
				return err
			}
			first := st.CachedInfo().State.FirstSeq
			r.mu.Lock()
			r.first = first
			r.mu.Unlock()
			for _, seq := range here {
				if seq < first {
					o--
				}
			}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.limit = ci.Config.MaxAckPending
		if settling == 0 && r.settled == settled {
			counted, unconfirmed, open, judged = true, ci.NumAckPending+int(ci.NumPending), o, j
		}
		return nil
	}
	if err := ask(); err != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		return nil, cmp.Or(r.failedLocked(), fmt.Errorf("mash: inbox: %w", err))
	}
	if !counted {
		_ = ask() // once at once; from here on a failure leaves what is known, and the next poll asks again
	}
	poll := time.After(receivePoll)
	var got []*Received
	// drain takes what waits, up to max.
	drain := func() (blocked bool, err error) {
		for len(got) < max {
			m, b, err := r.take(ctx)
			if m == nil {
				return b, err
			}
			got = append(got, m)
		}
		return false, nil
	}
	// answer is what Fetch returns: the mail taken, else err; never mail once the receiver has ended.
	answer := func(err error) ([]*Received, error) {
		r.mu.Lock()
		lost := r.failedLocked()
		r.mu.Unlock()
		switch {
		case lost != nil:
			return nil, lost
		case len(got) > 0: // mail that was sent again may have been taken after newer mail
			slices.SortFunc(got, func(a, b *Received) int { return cmp.Compare(a.Mail.Seq, b.Mail.Seq) })
			return got, nil
		}
		return nil, err
	}
	for {
		r.mu.Lock()
		changed, err := r.changed, r.failedLocked()
		// All is here: as many as the server had unacknowledged or pending. Full: the server sends no more.
		all := counted && open+r.judged-judged >= unconfirmed
		full, held := r.fullLocked(), r.holdsLimitLocked()
		// Or enough for max, or so much that the pull loop, which counts it, would soon ask for no more.
		enough := len(r.waiting) >= min(max-len(got), pullMessages/2)
		r.mu.Unlock()
		if err != nil {
			return answer(err)
		}
		// Not before: what the server sends again may come out of order, and the oldest goes first.
		if all || full || held || enough {
			blocked, err := drain()
			if err != nil {
				return answer(err)
			}
			r.mu.Lock()
			// Both anew: the drain may have taken the last one it may, or dropped copies, which makes room.
			full, held = r.fullLocked(), r.holdsLimitLocked()
			r.mu.Unlock()
			if len(got) >= max || (all || full || held) && !blocked {
				return answer(nil)
			}
		}
		select {
		case <-ctx.Done():
			if _, err := drain(); err != nil {
				return answer(err)
			}
			return answer(ctx.Err())
		case <-changed:
		case <-r.loss.done:
		case <-poll: // the server's count may have been too high: an acknowledgement was still on its way
			_ = ask()
			poll = time.After(receivePoll)
		}
	}
}

// Confirm says that the program is done with m. It returns nil only once the server has answered. Until ctx ends it
// tries again; a try that is given up on may still succeed later.
func (r *Receiver) Confirm(ctx context.Context, m *Received) error {
	if m == nil || m.r != r {
		return errors.New("mash: the message was not received here")
	}
	last := errors.New("the server has not answered yet")
	unconfirmed := func() error {
		return fmt.Errorf("mash: message #%d is not confirmed: %w (last try: %v)", m.Mail.Seq, ctx.Err(), last)
	}
	for {
		r.mu.Lock()
		if m.en.done {
			r.mu.Unlock()
			return nil
		}
		if err := r.failedLocked(); err != nil {
			r.mu.Unlock()
			return err
		}
		if ctx.Err() != nil {
			r.mu.Unlock()
			return unconfirmed()
		}
		msg := m.en.msg
		r.wg.Add(1)
		r.settled++
		r.settling++
		r.mu.Unlock()
		answer := make(chan error, 1)
		go r.confirmTry(m.en, msg, answer)
		select {
		case err := <-answer:
			if err == nil {
				return nil
			}
			last = err
		case <-ctx.Done():
			return unconfirmed()
		case <-r.loss.done: // the try may be stuck in the log line about the loss
			return r.endedDuring(m)
		case <-r.ctx.Done():
			return r.endedDuring(m)
		}
		select {
		case <-ctx.Done():
		case <-r.loss.done:
		case <-time.After(receivePoll):
		}
	}
}

// endedDuring is what Confirm returns when the receiver ends while a try is under way: nil when m is confirmed.
func (r *Receiver) endedDuring(m *Received) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m.en.done {
		return nil
	}
	return cmp.Or(r.failedLocked(), errReceiverStopped)
}

// confirmTry is one acknowledgement of msg. It does not end with the caller, so a late answer still counts.
func (r *Receiver) confirmTry(en *receiveEntry, msg jetstream.Msg, answer chan<- error) {
	defer r.wg.Done()
	ctx, cancel := context.WithTimeout(r.ctx, r.try)
	defer cancel()
	err := r.e.Confirm(ctx, msg)
	r.mu.Lock()
	r.settled++
	r.settling--
	if err == nil && !en.done {
		en.done, en.msg, en.p = true, nil, delivery.Pending{}
		r.open = max(r.open-1, 0)
	}
	r.changedLocked()
	r.mu.Unlock()
	answer <- err
}

// dropDone takes what is not above the ack floor out of aside, and the done mail off the list once no delivery of it can
// still be on its way. The server sends nothing again after it has answered the ack, so what it sent before is at most
// at the consumer sequence it names then. Deliveries arrive in that order, and arrive raises top under the lock under
// which it looks at the list. It also looks whether the mailbox was made anew: with enough mail waiting nothing else
// asks the server.
func (r *Receiver) dropDone() {
	if !r.e.nc.IsConnected() {
		return
	}
	r.mu.Lock()
	done := map[uint64]*receiveEntry{} // done, and after not known yet
	for seq, en := range r.list {
		switch {
		case !en.done || en.unnoted != nil: // the server sends an unnoted copy again
		case en.after == 0:
			done[seq] = en
		case r.top >= en.after:
			delete(r.list, seq)
		}
	}
	ask := len(done) > 0 || len(r.aside) > 0 || len(r.unchecked) > 0 || r.open > 0
	r.mu.Unlock()
	if !ask {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, r.try)
	defer cancel()
	ci, err := r.cons.Info(ctx)
	if err != nil {
		return // the next tick asks again
	}
	r.mu.Lock()
	anew := !ci.Created.Equal(r.created)
	r.mu.Unlock()
	if anew {
		// Step notes it, and looks only when no loop runs: ours may not have heard of it, so it is ended here.
		st, err := r.e.js.Stream(ctx, r.stream)
		if err == nil {
			r.endPull() // first: what giveUp hands back is not pulled again
			if streamIdentity(st.CachedInfo()) != r.identity {
				r.giveUp() // the stream made anew too: as in step
			}
		}
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.floor = ci.AckFloor.Stream
	for seq := range r.aside {
		if seq <= r.floor { // the server has it no more, deleted perhaps
			delete(r.aside, seq)
			r.settled++
		}
	}
	maps.DeleteFunc(r.unchecked, func(seq uint64, _ bool) bool { return seq <= r.floor })
	maps.DeleteFunc(r.renewals, func(seq uint64, _ bool) bool { return seq <= r.floor })
	maps.DeleteFunc(r.list, func(seq uint64, en *receiveEntry) bool { return en.unnoted != nil && seq <= r.floor })
	for seq, en := range done {
		if r.list[seq] != en || !en.done {
			continue
		}
		en.after = ci.Delivered.Consumer
		if r.top >= en.after {
			delete(r.list, seq)
		}
	}
}

// sendsNoMore is whether the server sends no mail now: the pull loop asks for nothing, or as much mail is unconfirmed
// as the consumer allows. Only for run, whose pull is.
func (r *Receiver) sendsNoMore() bool {
	if r.pull.full() {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fullLocked()
}

// fullLocked is whether as much mail is unconfirmed as the consumer allows. What is below first, the mailbox has
// dropped, and the server does not count it.
func (r *Receiver) fullLocked() bool {
	if r.limit <= 0 {
		return false
	}
	n := r.open + len(r.aside)
	for seq := range r.aside {
		if seq < r.first {
			n--
		}
	}
	for seq, en := range r.list {
		if !en.done && seq < r.first {
			n--
		}
	}
	return n >= r.limit
}

// lookForCredential looks for a credential delivery when the server sends no more: behind mail that the program
// does not take, a renewal would wait until the old credential has run out. One look at a time, beside run.
func (r *Receiver) lookForCredential() {
	if r.pull == nil || !r.e.nc.IsConnected() || !r.sendsNoMore() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.looking || r.failedLocked() != nil {
		return
	}
	r.looking = true
	r.wg.Add(1)
	// From the ack floor: a delivery above it may have been given back, to us or an earlier program, and not come again.
	// What was read here need not be read again.
	go r.look(slices.Sorted(maps.Keys(r.renewals)), max(r.floor, r.looked))
}

// look reads the deliveries at again, then the mail stored after the sequence after, for a credential delivery, and
// installs it. It acknowledges nothing: the delivery that comes later finds the credential already held.
func (r *Receiver) look(again []uint64, after uint64) {
	defer r.wg.Done()
	looked := after
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.looked, r.looking = looked, false
	}()
	e := r.e
	ctx, cancel := credentialScanContext(r.ctx)
	defer cancel()
	s, err := e.js.Stream(ctx, r.stream)
	if err != nil || streamIdentity(s.CachedInfo()) != r.identity {
		return
	}
	state := s.CachedInfo().State
	r.mu.Lock()
	r.first = state.FirstSeq
	r.mu.Unlock()
	incomplete := func() error {
		if ctx.Err() != nil && r.ctx.Err() == nil {
			return ErrCredentialScanIncomplete
		}
		return nil
	}
	var putBack uint64 // the newest delivery that is to be tried again
	// scan reads from start to last; on is false when nothing more is to be read now.
	scan := func(start, last uint64) (scanned uint64, on bool) {
		scanned, err := e.scanCredentials(ctx, s, start, last, incomplete,
			func(raw *jetstream.RawStreamMsg) (bool, error) {
				if !e.mayAck(delivery.Pending{}) {
					return true, errNameNotHeld
				}
				taken, report, terr := TakeCredentialContext(ctx, e.cfg.Creds, e.ident, raw.Header, raw.Data)
				if errors.Is(terr, credswap.ErrNotNewer) {
					return false, nil // a later one was installed meanwhile
				}
				switch e.settleCredential(taken, report, terr, r.tidy, func() {}) {
				case credentialLost:
					return true, errNameNotHeld
				case credentialRetry: // the next tick reads it by itself, and the cursor goes on
					putBack = raw.Sequence
					r.mu.Lock()
					r.renewals[raw.Sequence] = true
					r.mu.Unlock()
				}
				return false, nil
			})
		if r.ctx.Err() != nil || errors.Is(err, errNameNotHeld) || errors.Is(err, ErrCredentialScanIncomplete) {
			return scanned, false
		}
		if err != nil {
			e.log.Printf("looking for a credential delivery: %v", err)
		}
		return scanned, true
	}
	for _, seq := range again {
		scanned, on := scan(seq, seq)
		if scanned >= seq && putBack != seq { // settled
			r.mu.Lock()
			delete(r.renewals, seq)
			r.mu.Unlock()
		}
		if !on {
			return
		}
	}
	// The next tick goes on where this one stopped.
	if start := max(state.FirstSeq, after+1); start <= state.LastSeq {
		scanned, _ := scan(start, state.LastSeq)
		looked = max(after, scanned)
	}
}

// stillWorking tells the server of every unconfirmed mail that it is still worked on, so that it is not sent again.
func (r *Receiver) stillWorking() {
	r.mu.Lock()
	var msgs []jetstream.Msg
	for _, en := range r.list {
		if !en.done {
			msgs = append(msgs, en.msg)
		}
	}
	r.mu.Unlock()
	if len(msgs) == 0 || !r.e.mayAck(delivery.Pending{}) {
		return
	}
	for _, m := range msgs {
		_ = m.InProgress()
	}
}
