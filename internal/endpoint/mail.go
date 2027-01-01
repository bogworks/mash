package endpoint

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/msgref"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// Deliverer is delivery.Deliverer.
type Deliverer = delivery.Deliverer

// UrgentHeader marks a message urgent: a signature by the sender's key over the message (sap.SignUrgent). Only a
// verified sender's mark that verifies counts; urgent mail wakes a hooked session at once.
const UrgentHeader = "Mash-Urgent"

// KindHeader carries the sender's kind (kind.Kind). Missing or unknown reads as task on receipt (kind.Of): an old sender's mail wakes.
const KindHeader = "Mash-Kind"

// InReplyToHeader carries the seq a message answers and the sender's signature over it, "<seq>.<sig>"
// (sap.SignInReplyTo, ADR 0063). Only a value that verifies is ever shown; an older sender's bare decimal is ignored.
const InReplyToHeader = "Mash-In-Reply-To"

// ViaHeader is the sender's signed declaration that the message relays or quotes message #seq of its own inbox, whose
// sender was origin: "<origin>#<seq>.<sig>" (sap.SignVia, ADR 0063). Only a value that verifies is ever shown.
const ViaHeader = "Mash-Via"

// InstanceHeader carries the sender's instance id and its signature over it
// (sap.Identity.SignInstance). Only a value that verifies is ever shown.
const InstanceHeader = "Mash-Sender-Instance"

// CredentialHeader marks a message as a credential delivery (ADR 0218): the body is a user JWT alone, for the endpoint's
// own key, and its value is the delivery's version (CredentialVersion). The receiver does not read the sender's trust
// label: the JWT's own signature and the receiver checks (credswap.Check) decide. Senders also set KindHeader to fyi.
const CredentialHeader = "Mash-Credential"

// CredentialVersion is the one version of a credential delivery this mash reads. Any other value is reported and
// nothing is replaced.
const CredentialVersion = "1"

// maxPending flushes a batch early so a flood can't grow it without bound.
const maxPending = 200

// MaxSignedAge bounds how long before its storage a message may have been
// signed. Older (or future) signatures are labelled stale: a replayed capture.
var MaxSignedAge = 5 * time.Minute

// shownName is the sender as displayed when it is not proven: a short form of its key, never a self-declared name (an
// endpoint's address is shown only from the directory, see classify).
func shownName(h sap.SenderHeader) string {
	if len(h.User) > 8 {
		return h.User[:4] + "…" + h.User[len(h.User)-4:]
	}
	return "?"
}

// senderInstance is the sender's instance id, only when the sender's own key
// signed it onto this very message and the message itself verified.
func senderInstance(hdr nats.Header, trust sap.Trust, h sap.SenderHeader) string {
	if trust != sap.TrustVerified && trust != sap.TrustStale {
		return ""
	}
	inst, _ := sap.VerifyInstance(hdr.Get(InstanceHeader), h)
	return inst
}

// senderMarks are the sender's signed in-reply-to and via declarations, only when they verify for this very message and
// the message itself verified (or is stale, like the instance). ReplyTo is 0 and via empty otherwise: the old bare
// decimal, a forged or moved signature and a malformed value are ignored, never shown and never an error. via reads
// "<origin> #<seq>".
func senderMarks(hdr nats.Header, trust sap.Trust, h sap.SenderHeader) (replyTo uint64, via string) {
	if trust != sap.TrustVerified && trust != sap.TrustStale {
		return 0, ""
	}
	replyTo, _ = sap.VerifyInReplyTo(h, hdr.Get(InReplyToHeader))
	if origin, seq, ok := sap.VerifyVia(h, hdr.Get(ViaHeader)); ok {
		via = origin + " #" + strconv.FormatUint(seq, 10)
	}
	return replyTo, via
}

// classify verifies a stored message and names its sender (spec section 4), through the SDK. values is every
// Agent-Sender value of the message. storedAt is when the stream stored it. ok is false for forged or malformed
// mail, which is never shown.
func (e *Endpoint) classify(subject string, values []string, data []byte, storedAt time.Time) (from string, trust sap.Trust, h sap.SenderHeader, ok bool) {
	from, trust, h, ok, _ = e.classifyRead(subject, values, data, storedAt)
	return from, trust, h, ok
}

// lookedUpFn, set only by tests, runs after classifyRead looked a sender up and before it goes on.
var lookedUpFn atomic.Pointer[func()]

// classifyRead is classify. unread is why the sender's record could not be read: unknown-signer is then no verdict.
func (e *Endpoint) classifyRead(subject string, values []string, data []byte, storedAt time.Time) (from string, trust sap.Trust, h sap.SenderHeader, ok bool, unread error) {
	h, trust = sapsdk.VerifyStored(values, subject, data)
	switch trust {
	case sap.TrustForged, sap.TrustMalformed:
		return "", trust, h, false, nil
	case sap.TrustAbsent:
		return "?", trust, h, true, nil
	case sap.TrustClaimed:
		return shownName(h), trust, h, true, nil
	}
	e.mu.RLock()
	name := e.byUser[h.User]
	e.mu.RUnlock()
	if name == "" || (h.Name != "" && h.Name != name) {
		// The directory cache may predate the sender (it is re-read every DirectoryPoll): read that one record now,
		// once, before the message is called unknown-signer and, by default, dropped for good.
		// What the look-up found counts, also when a load drops it again. With nothing found the cache is asked again: a
		// load may have installed the sender meanwhile.
		_, name, unread = e.reloadSender(h)
		if hp := lookedUpFn.Load(); hp != nil {
			(*hp)()
		}
		if name == "" {
			e.mu.RLock()
			name = e.byUser[h.User]
			e.mu.RUnlock()
		}
	}
	if name == "" || (h.Name != "" && h.Name != name) {
		return shownName(h), sap.TrustUnknownSigner, h, true, unread
	}
	if signed, err := time.Parse(time.RFC3339Nano, h.TS); err == nil {
		if age := storedAt.Sub(signed); age > MaxSignedAge || age < -sap.LiveSkew {
			return name, sap.TrustStale, h, true, nil
		}
	}
	return name, sap.TrustVerified, h, true, nil
}

// seenSet is the recipient's memory of signed mail already shown, keyed by (user, nonce) with the stream sequence and
// store time it was shown at. It serves two purposes. A redelivery (a lost ack, a nak) has the same stream sequence and
// store time as the delivery shown (a stream made anew starts its sequences again): it is dropped. A second message
// with the same (user, nonce) and a different sequence is either a replay or a re-send of a deterministic "send --id" nonce: inside the stream's duplicate window of one shown, before
// or after it, it is dropped (the stream would have dropped a genuine re-send itself, so this is a replay). Stored a
// window or more away from every one shown, it is a new send and is shown (mail does not always come in stream order:
// what was not acknowledged is sent again), unless it carries the same signed timestamp: a genuine re-send is signed
// afresh with a new timestamp, so the same one means the same signed bytes copied. Such a copy is dropped for as long
// as its signature could still be shown as verified, so the two windows line up. Every signed timestamp shown for a
// (user, nonce) is remembered, not just the latest, so a copy of the original after a re-send is still dropped, and so
// is a copy of a mail that was itself dropped as a repeat (which opens no window). The timestamps are kept as long as
// the key is in the set, seenPerKey of each kind at most. When the set is large, a key leaves it once everything
// remembered of it, the dropped repeats too, is past the duplicate window and its signatures could no longer be shown
// as verified. With ack floors that age is counted back from the settled mail, not only from the mail just shown: mail
// does not always come in stream order, and a copy of a key may still come until the floor has passed mail stored the
// retention later. The shown stream sequences are kept separately for the whole session, so a redelivery whose nonce
// entry was pruned is still dropped (codex on #122). A shown sequence is forgotten only once the consumer's confirmed
// ack floor has passed it: a sequence at or below the floor is acknowledged and is never redelivered, while one above
// it (a lost ack, a nak) may be, however many later messages have been shown. The floor is asked for only when the set
// has reached seqPruneAt, or holds 256 keys, at most once per seqPruneEvery for both. If it cannot be read or has not
// moved, no sequence is pruned and the set grows; there is no cap, as an unbounded set of 8-byte keys grows slowly and
// forgetting an unacknowledged sequence would show mail twice.
type seenSet struct {
	window time.Duration
	m      map[string]seenEntry
	seqs   map[msgref.Ref]time.Time // (stream, sequence) of signed mail shown -> its store time

	// ackFloors is each stream's consumer's ack floor (stream sequence); false when unknown. A stream with none has no
	// sequence pruned. Each stream's shown sequences are pruned by its own floor only; the (user, nonce) keys are global.
	ackFloors  map[string]func() (uint64, bool)
	pruneAt    int           // set size from which the ack floors are consulted
	pruneEvery time.Duration // minimum time between ack floor reads
	lastCheck  time.Time
	lastFloor  map[string]uint64
	// settled is, per stream, the latest store time of a shown sequence the floor has passed: what was stored up to then
	// does not come again. Kept here, as the sequences are pruned.
	settled map[string]time.Time
}

const (
	seqPruneAt    = 1 << 17
	seqPruneEvery = 30 * time.Second
	// seenPerKey bounds the signed timestamps of one key. Deliveries shown are at least a window (2 minutes) apart, so
	// this many span more than 34 hours.
	seenPerKey = 1024
)

type seenEntry struct {
	ref msgref.Ref           // the delivery shown that was stored last
	at  time.Time            // its store time
	tss map[string]time.Time // every signed timestamp shown for the key -> the store time it was shown at
	// left holds the signed timestamps of mail dropped as a repeat -> the earliest store time.
	left map[string]time.Time
}

func newSeenSet(window time.Duration) *seenSet {
	return &seenSet{window: window, m: map[string]seenEntry{}, seqs: map[msgref.Ref]time.Time{}, pruneAt: seqPruneAt, pruneEvery: seqPruneEvery}
}

// dup reports whether p repeats mail already recorded.
func (s *seenSet) dup(p delivery.Pending) bool {
	if p.Key == "" {
		return false
	}
	if s.shown(p) {
		return true
	}
	en, ok := s.m[p.Key]
	if !ok {
		return false
	}
	// near reports whether p was stored less than a window before or after at.
	near := func(at time.Time) bool {
		d := p.Mail.At.Sub(at)
		return d < s.window && d > -s.window
	}
	if en.delivery(p) || near(en.at) {
		return true
	}
	for _, at := range en.tss {
		if near(at) {
			return true
		}
	}
	// Past the window: the same signed timestamp is a copy of the signed bytes, a new one a genuine re-send.
	_, copied := en.tss[p.Ts]
	if !copied { // a copy is stored after what it is a copy of: an earlier one, or its own redelivery, was not shown yet
		at, ok := en.left[p.Ts]
		copied = ok && p.Mail.At.After(at)
	}
	return p.Ts != "" && copied
}

// leave remembers the signed timestamp of p, which is dropped as a repeat, so that a later copy of it is known.
func (s *seenSet) leave(p delivery.Pending) {
	if p.Key == "" || p.Ts == "" || s.shown(p) {
		return
	}
	en := s.m[p.Key]
	if _, ok := en.tss[p.Ts]; ok {
		return
	}
	if en.left == nil {
		en.left = map[string]time.Time{}
	}
	if at, ok := en.left[p.Ts]; !ok || p.Mail.At.Before(at) {
		en.left[p.Ts] = p.Mail.At
	}
	trimSeen(en.left)
	s.m[p.Key] = en
}

// trimSeen takes the oldest by store time out of m until it holds seenPerKey.
func trimSeen(m map[string]time.Time) {
	for len(m) > seenPerKey {
		var oldest string
		var first time.Time
		for ts, at := range m {
			if first.IsZero() || at.Before(first) {
				oldest, first = ts, at
			}
		}
		delete(m, oldest)
	}
}

// shown reports whether the delivery p is listed among the sequences shown.
func (s *seenSet) shown(p delivery.Pending) bool {
	at, ok := s.seqs[refOf(p.Mail)]
	return ok && at.Equal(p.Mail.At)
}

// delivery reports whether p is the delivery en names.
func (en seenEntry) delivery(p delivery.Pending) bool {
	return en.ref == refOf(p.Mail) && en.at.Equal(p.Mail.At)
}

// shownSeq reports whether p is a delivery already shown: a redelivery, not a copy.
func (s *seenSet) shownSeq(p delivery.Pending) bool { return s.shown(p) || s.m[p.Key].delivery(p) }

// Forget undoes mark for p, a message that was recorded but not shown (a held message dropped unacked): its
// redelivery must be shown, not taken for a repeat.
func (s *seenSet) Forget(p delivery.Pending) {
	if s == nil || p.Key == "" {
		return
	}
	if s.shown(p) {
		delete(s.seqs, refOf(p.Mail))
	}
	en, ok := s.m[p.Key]
	if !ok {
		return
	}
	if at, ok := en.tss[p.Ts]; ok && at.Equal(p.Mail.At) { // its own, not that of a mail it is a copy of
		delete(en.tss, p.Ts)
	}
	if en.delivery(p) {
		en.ref, en.at = msgref.Ref{}, time.Time{} // timestamps of other shown mail and of dropped repeats stay
		s.m[p.Key] = en
	}
	if len(en.tss) == 0 && len(en.left) == 0 && en.ref == (msgref.Ref{}) {
		delete(s.m, p.Key)
	}
}

// retention is how long after its store time an entry is kept: until it is past the duplicate window and its
// signature could no longer be shown as verified.
func (s *seenSet) retention() time.Duration {
	return max(s.window, MaxSignedAge+sap.LiveSkew)
}

// Mark records p as shown and, when the set is large, forgets the other keys of which everything, shown or dropped as a
// repeat, was stored at least the retention before it, and, with ack floors, before the settled mail of every stream.
func (s *seenSet) Mark(p delivery.Pending) {
	if p.Key == "" {
		return
	}
	large := len(s.m) >= 256
	en := s.m[p.Key]
	if en.tss == nil {
		en.tss = map[string]time.Time{}
	}
	if p.Ts != "" {
		delete(en.left, p.Ts) // shown: from here on forget decides about it
		en.tss[p.Ts] = p.Mail.At
		trimSeen(en.tss)
	}
	if !p.Mail.At.Before(en.at) { // an older mail does not move the latest back
		en.ref, en.at = refOf(p.Mail), p.Mail.At
	}
	s.m[p.Key] = en
	s.seqs[refOf(p.Mail)] = p.Mail.At
	s.pruneSeqs(large)
	if large {
		s.forgetKeys(p)
	}
}

// forgetKeys forgets the old keys, but not that of p, the mail just shown.
func (s *seenSet) forgetKeys(p delivery.Pending) {
	from := p.Mail.At // ages are counted back from here
	for stream := range s.ackFloors {
		if at := s.settled[stream]; at.Before(from) {
			from = at // the zero time, with nothing settled: no key is old
		}
	}
	old := func(at time.Time) bool { return from.Sub(at) >= s.retention() }
entries:
	for k, en := range s.m {
		if k == p.Key || !old(en.at) { // the zero time is old: the loops decide then
			continue
		}
		for _, times := range []map[string]time.Time{en.tss, en.left} { // one may be later than at
			for _, at := range times {
				if !old(at) {
					continue entries
				}
			}
		}
		delete(s.m, k)
	}
}

// pruneSeqs reads the ack floors, when the sequences or the keys (manyKeys) are many enough to be worth it and they
// have not been read too recently. It notes what is settled, and forgets the shown sequences the consumer has
// acknowledged when there are many of them.
func (s *seenSet) pruneSeqs(manyKeys bool) {
	prune := len(s.seqs) >= s.pruneAt
	if len(s.ackFloors) == 0 || !prune && !manyKeys {
		return
	}
	now := time.Now()
	if !s.lastCheck.IsZero() && now.Sub(s.lastCheck) < s.pruneEvery {
		return
	}
	s.lastCheck = now
	if s.lastFloor == nil {
		s.lastFloor, s.settled = map[string]uint64{}, map[string]time.Time{}
	}
	floors := map[string]uint64{}
	for stream, read := range s.ackFloors {
		if floor, ok := read(); ok && floor > s.lastFloor[stream] {
			floors[stream] = floor
			if prune { // else its sequences are still to be pruned
				s.lastFloor[stream] = floor
			}
		}
	}
	if len(floors) == 0 {
		return
	}
	for q, at := range s.seqs {
		// A stream's floor settles and prunes that stream's refs only.
		if floor, ok := floors[q.Stream]; ok && q.Seq <= floor {
			if at.After(s.settled[q.Stream]) {
				s.settled[q.Stream] = at
			}
			if prune {
				delete(s.seqs, q)
			}
		}
	}
}

// consumerAckFloor reads the consumer's ack floor (the stream sequence of the highest contiguously acked message). It
// logs the first failure only.
func (e *Endpoint) consumerAckFloor(cons jetstream.Consumer) func() (uint64, bool) {
	warned := false
	return func() (uint64, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		info, err := cons.Info(ctx)
		if err != nil {
			if !warned {
				warned = true
				e.log.Printf("consumer info (ack floor) unavailable, shown sequences are not pruned: %v", err)
			}
			return 0, false
		}
		return info.AckFloor.Stream, true
	}
}

// wakingProbe reads the consumer's and the inbox stream's state (the stream named stream) from the server for the
// waking tracker.
func (e *Endpoint) wakingProbe(cons jetstream.Consumer, stream string) wakingProbe {
	return func(ctx context.Context) (uint64, int, uint64, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		t0 := time.Now()
		ci, err := cons.Info(ctx)
		if err != nil {
			return 0, 0, 0, err
		}
		e.noteServerTime(ci.TimeStamp, t0, time.Now())
		s, err := e.js.Stream(ctx, stream)
		if err != nil {
			return 0, 0, 0, err
		}
		return ci.NumPending, ci.NumAckPending, s.CachedInfo().State.FirstSeq, nil // Stream() read the info just now
	}
}

// dupWindow is how long the recipient treats a repeated nonce as a replay: the inbox stream's duplicate window.
func (e *Endpoint) dupWindow() time.Duration {
	if e.duplicateWindow > 0 {
		return e.duplicateWindow
	}
	return store.InboxDuplicateWindow
}

// checksAtOnce is how many messages of the serve loop have their stored copy read at the same time (checkDelivered).
// One after the other, each read costs a round trip to the server.
const checksAtOnce = 16

// checkAhead is a delivered message and the read of its stored copy, started before its turn to be judged.
type checkAhead struct {
	m    jetstream.Msg
	done chan struct{} // closed when mail and err are set; nil when no read was started
	mail bool
	err  error
}

// consume starts the inbox consumer, its judge and its delivery worker. The consumer's
// callback only starts the read of the stored copy and lines the message up; one goroutine judges the messages in the
// order of delivery, each once its read has ended, and queues the mail; one worker goroutine gathers messages
// until SettleMS pass with no new one, pushes them as one event, then acks
// them (a failed write naks them for redelivery). Being the only writer, the
// worker keeps stream order and makes de-duplication exact. The returned
// stop waits for the consumer to close and the worker to finish.
func (e *Endpoint) consume(ctx context.Context, deliver Deliverer) (func(), error) {
	if !e.graceWait(ctx) { // a takeover from a live serve of this session: let it stop first
		return func() {}, nil
	}
	stream := e.ident.InboxStream()
	// The refusal state is tied to the stream's identity before the first message is handled, whatever SetSpool did: a
	// redelivery of mail already refused is found refused. A failure is a startup error, nothing is consumed.
	id, err := e.bindRefusals(ctx)
	if err != nil {
		return nil, fmt.Errorf("mash: refused-mail state not tied to the inbox stream: %w", err)
	}
	if err := e.markJudging(id, func() uint64 { return e.judgingFloor(ctx) }); err != nil {
		// best effort: without the marker a shell keeps refusing mail of a signer that has left (the old behaviour)
		e.log.Printf("refused-mail marker not written: %v", err)
	}
	// The one-time scan of the stored mail finishes before the consumer exists: nothing is delivered until the scanned
	// line is written, and mail that arrives meanwhile waits in the stream (REQ-006 item 3, CHG-16).
	if err := e.scanStored(ctx); err != nil {
		return nil, fmt.Errorf("mash: stored mail not checked: %w", err)
	}
	e.markOldRefusalsTold(ctx) // before the first new refusal of this run
	cons, err := e.js.Consumer(ctx, stream, store.Consumer)
	if err != nil {
		return nil, fmt.Errorf("mash: inbox consumer: %w", err)
	}
	queue := make(chan delivery.Pending, maxPending)
	// The startup messages are those the consumer held unacked or pending, all at or below Delivered + NumPending, read in
	// one consumer info (no extra round trip; startup is budgeted). A gap among the pending (a deleted message) only
	// lowers this bound, which delays readiness to the server's rule and never makes it early; a later arrival is above it.
	ci := cons.CachedInfo()
	e.waking.start(int(ci.NumPending)+ci.NumAckPending, ci.Delivered.Stream+ci.NumPending, true, e.wakingProbe(cons, stream))
	e.startJudged(id, ci.Delivered.Stream, ci.Delivered.Consumer)
	quit := make(chan struct{})
	workerDone := make(chan struct{})
	go e.deliverLoop(deliver, queue, quit, workerDone, map[string]func() (uint64, bool){"": e.consumerAckFloor(cons)})

	judgeOne := func(a *checkAhead) {
		p, checked, ok := e.judgeWith(ctx, a.m, func(seq uint64) (bool, error) {
			if a.done == nil {
				return e.checkDelivered(ctx, a.m, seq)
			}
			<-a.done
			return a.mail, a.err
		})
		if checked {
			defer e.waking.received(refOf(p.Mail))
		}
		if !ok {
			return
		}
		e.waking.add(refOf(p.Mail), p.Mail.Urgent || e.wakes(p.Mail))
		select {
		case queue <- p:
		case <-quit:
		}
	}
	// The message being judged and those lined up are at most checksAtOnce: the callback waits for room.
	ahead := make(chan *checkAhead, checksAtOnce-1)
	handler := func(m jetstream.Msg) {
		a := &checkAhead{m: m}
		meta, err := m.Metadata()
		if err == nil && !e.leaseGone.Load() { // without the lease nothing is read: the judge nak's the message at once
			a.done = make(chan struct{})
		}
		select {
		case ahead <- a:
		case <-quit:
			return
		}
		if a.done == nil {
			return
		}
		go func() {
			defer close(a.done)
			if e.beforeCheck != nil {
				if a.err = e.beforeCheck(ctx, meta.Sequence.Stream); a.err != nil {
					return
				}
			}
			a.mail, a.err = e.checkDelivered(ctx, m, meta.Sequence.Stream)
		}()
	}
	cc, err := pullInbox(e.nc, stream, store.Consumer, pullExpires, pullHeartbeat, handler, e.log.Printf)
	if err != nil {
		close(quit)
		<-workerDone
		return nil, fmt.Errorf("mash: consume: %w", err)
	}
	var stopped atomic.Bool // what is lined up is then left, as what the pull loop has not handed over is
	judged := make(chan struct{})
	go func() {
		defer close(judged)
		for {
			var a *checkAhead
			select {
			case a = <-ahead:
			case <-cc.Closed(): // no more comes
				select {
				case a = <-ahead:
				default:
					return
				}
			}
			if stopped.Load() {
				continue
			}
			judgeOne(a)
			// A judge that did not wait for the read (mail refused before) waits here, so that no more than checksAtOnce
			// run. Without the lease nothing is waited for.
			if a.done != nil && !e.leaseGone.Load() {
				<-a.done
			}
		}
	}()
	return func() {
		// A serve that has lost its lease drains instead of stopping: Stop discards what the client already pulled into its
		// buffer, and mail discarded unacked is not redelivered to the new holder until the consumer's AckWait (30 s). Drain
		// hands each buffered message to the handler, and the judge nak's it (the lease is gone) so the new holder gets it
		// at once.
		if e.leaseGone.Load() {
			cc.Drain()
		} else {
			stopped.Store(true)
			cc.Stop()
		}
		late, cancel := context.WithTimeout(context.Background(), 5*time.Second) // for the callback and the judge together
		defer cancel()
		for _, done := range []<-chan struct{}{cc.Closed(), judged} {
			select {
			case <-done:
			case <-late.Done():
			}
		}
		close(quit)
		<-workerDone
	}, nil
}

// judge decides what a delivered message is. ok is true for mail to hand on, and p is that mail. With ok false the
// message is disposed of here (refused, a credential, malformed, nak'd). checked is true when it was judged: its number
// is then in p, also when ok is false.
func (e *Endpoint) judge(ctx context.Context, m jetstream.Msg) (p delivery.Pending, checked, ok bool) {
	return e.judgeWith(ctx, m, func(seq uint64) (bool, error) { return e.checkDelivered(ctx, m, seq) })
}

// judgeWith is judge with check giving what checkDelivered says of m.
func (e *Endpoint) judgeWith(ctx context.Context, m jetstream.Msg, check func(seq uint64) (bool, error)) (p delivery.Pending, checked, ok bool) {
	meta, err := m.Metadata()
	if err != nil {
		e.log.Printf("message without metadata: %v", err)
		_ = m.Term()
		return p, false, false
	}
	ref := MsgRef{Seq: meta.Sequence.Stream}
	e.noteDelivered(meta)
	if meta.NumDelivered > 1 && !e.noRecords {
		// A redelivery of mail already refused (its ack was lost): still refused, whatever the directory or the
		// setting says now. Acknowledged without a second count.
		if id := e.refusedStream.Load(); id != nil && e.refusedSeq(ref.Seq, *id) {
			if err := e.reconcileRefusedCount(*id); err != nil {
				e.log.Printf("refused count not repaired: %v", err)
			}
			e.noteJudged(ref.Seq, true)
			if e.mayAck(delivery.Pending{}) {
				_ = m.Ack()
			} else {
				_ = m.Nak()
			}
			return p, false, false
		}
	}
	if e.leaseGone.Load() {
		e.noteJudged(ref.Seq, false)
		_ = m.NakWithDelay(time.Second) // the lease is gone: not queued, not acked; redelivered after a second, not in a loop
		return p, false, false
	}
	mail, err := check(ref.Seq)
	if err != nil {
		// Not known, so neither delivered nor refused: tried again.
		// Silent only when called off: a Receiver's try has a deadline, and one that runs out is told of.
		if !errors.Is(ctx.Err(), context.Canceled) {
			e.log.Printf("#%s not checked, tried again: %v", FormatMsgRef(ref), err)
		}
		e.noteJudged(ref.Seq, false)
		_ = m.NakWithDelay(time.Second)
		return p, false, false
	}
	p.Mail.Seq, checked = ref.Seq, true
	if !mail {
		// Not mail of this inbox: refused before the signature or a credential in it
		// is looked at, with the one terminal disposition of a malformed message.
		e.refuseMalformedMsg(m, ref.Seq, sapsdk.ClassNotVerified)
		return p, true, false
	}
	if len(m.Headers().Values(CredentialHeader)) > 0 {
		// A credential delivery is mash's own, never mail for the session (ADR 0218): see handleCredential.
		e.noteJudged(ref.Seq, true) // never refused and never mail, whatever becomes of the delivery
		e.handleCredential(m)
		return p, true, false
	}
	// The sender's signature binds the subject the message was stored under, so classify checks it against the
	// stored subject.
	from, trust, h, ok, unread := e.classifyRead(m.Subject(), m.Headers().Values(sap.HeaderName), m.Data(), meta.Timestamp)
	if !ok && trust == sap.TrustMalformed {
		// A malformed header: never handed to a session, never spooled, one terminal disposition (REQ-006 item 5).
		// The class comes from the SDK's pure classifier, the function the scan calls too.
		_, class := sapsdk.Classify(m.Subject(), m.Headers().Values(sap.HeaderName), m.Data())
		e.refuseMalformedMsg(m, ref.Seq, class)
		return p, true, false
	}
	if !ok {
		e.dropped.Add(1)
		e.log.Printf("dropped #%s: %s sender header (claimed user %s)", FormatMsgRef(ref), trust, h.User)
		e.noteJudged(ref.Seq, true)
		if e.verdict() == verdictHeld {
			_ = m.Ack()
		}
		return p, true, false
	}
	if unread != nil && e.refuses(trust) && !e.deliveredEarlier(ref.Seq) {
		// The sender's record could not be read, so neither delivered nor refused: tried again, for as long as it takes.
		if e.tellUnread(h) {
			e.log.Printf("#%s not checked, tried again: %v", FormatMsgRef(ref), unread)
		}
		e.noteJudged(ref.Seq, false)
		_ = m.NakWithDelay(unreadRetryDelay(meta.NumDelivered))
		return p, false, false
	}
	if e.refuses(trust) && !e.deliveredEarlier(ref.Seq) {
		// Dropped and counted, never delivered: acked so it is not redelivered for ever. The sender is told nothing.
		// Without the lease the new holder gets it (and counts it), so it is nak'd, not counted.
		if e.mayAck(delivery.Pending{}) {
			recorded, _ := e.refuse(ref.Seq, claimedAddress(h, from), trust)
			if e.refusedHook != nil {
				e.refusedHook()
			}
			e.noteJudged(ref.Seq, recorded)
			// Recording can take seconds: the lease is checked again right before the ack, and on a loss the
			// record stays (never taken back) and the message is nak'd: the new holder finds it refused on the
			// redelivery and acks it without counting again. A handover can overcount by one.
			if !recorded {
				// Not recorded: acking would let the message read as mail later. Retried.
				_ = m.NakWithDelay(time.Second)
			} else if e.mayAck(delivery.Pending{}) {
				_ = m.Ack()
			} else {
				_ = m.Nak()
			}
		} else {
			e.noteJudged(ref.Seq, false)
			_ = m.Nak()
		}
		return p, true, false
	}
	var key string
	if trust == sap.TrustVerified || trust == sap.TrustUnknownSigner || trust == sap.TrustStale {
		key = h.User + "\x00" + h.Nonce
	}
	replyTo, via := senderMarks(m.Headers(), trust, h)
	if v, err := e.viaAllowed(via); err != nil {
		e.log.Printf("#%s: relay declaration not honoured: %v", FormatMsgRef(ref), err)
		via = v
	}
	p = delivery.Pending{Msg: m, Wire: delivery.WireSize(m.Subject(), m.Headers()), Key: key, Ts: h.TS, Mail: render.Mail{ReplyTo: replyTo, Via: via, Seq: ref.Seq, From: from, Trust: trust,
		At: meta.Timestamp, Body: m.Data(), Instance: senderInstance(m.Headers(), trust, h), Owner: e.ownerOf(from),
		Urgent: trust == sap.TrustVerified && sap.VerifyUrgent(m.Headers().Get(UrgentHeader), h),
		Kind:   kind.Of(m.Headers().Get(KindHeader))}}
	e.relayInboundRef(ref, from, trust, via)
	p.Again = e.noteKey(p)
	e.noteJudged(ref.Seq, !p.Again)
	return p, true, true
}

// deliverLoop is the single writer of channel events (see consume).
func (e *Endpoint) deliverLoop(deliver Deliverer, queue <-chan delivery.Pending, quit <-chan struct{}, done chan<- struct{}, ackFloors map[string]func() (uint64, bool)) {
	defer close(done)
	settle := time.Duration(e.cfg.SettleMS) * time.Millisecond
	seen := newSeenSet(e.dupWindow()) // signed mail already shown, see seenSet
	seen.ackFloors = ackFloors
	d := e.Delivery()
	tick := time.NewTicker(delivery.SpoolCheck)
	defer tick.Stop()
	// The spool lock waits of this loop follow serve's context and end with quit too: stop joins this loop.
	lctx, lcancel := context.WithCancel(e.serveCtx())
	defer lcancel()
	go func() {
		select {
		case <-quit:
			lcancel()
		case <-lctx.Done():
		}
	}()
	h := delivery.NewHeld(lctx, seen)
	for {
		var batch []delivery.Pending
		select {
		case <-quit:
			d.ReleaseOnQuit(h, nil, queue) // held messages stay unacked: redelivered to the next session
			return
		case <-tick.C:
			d.SettleHeld(deliver, h)
			continue
		case req := <-d.BindRequests():
			d.ServeBind(lctx, req)
			continue
		case p := <-queue:
			batch = append(batch, p)
		}
	gather:
		for len(batch) < maxPending {
			select {
			case <-quit:
				d.ReleaseOnQuit(h, batch, queue) // unacked: redelivered to the next session
				return
			case p := <-queue:
				batch = append(batch, p)
			case <-time.After(settle):
				break gather
			}
		}
		d.DropHeld(h)
		if batch = e.dropUnleased(batch); len(batch) == 0 {
			continue
		}
		if d.HoldsWithoutSpool(batch) {
			continue // no spool and no channel: mail stays in the inbox, unacked
		}
		show := e.dedupe(batch, seen, h)
		show = d.AckShownBefore(show)
		if len(show) == 0 {
			continue
		}
		if d.Hooked() {
			e.spoolBatch(deliver, show, h, seen)
			continue
		}
		e.deliverBatch(deliver, show, seen)
	}
}

// dedupe drops signed mail already shown (acking it) or repeated within the batch. A delivery of a message still held
// in the spool is never acked or shown (codex H1 on #21): no hook has shown it, so acking would break "acked only
// once drained". It replaces the held handle, so the eventual ack and keep-alives use the newest delivery. The same
// goes for a second delivery of a message of this batch, which is on its way to be shown but has not been: when this
// loop was held up for longer than the ack wait, both deliveries are gathered together.
func (e *Endpoint) dedupe(batch []delivery.Pending, seen *seenSet, h *delivery.Held) []delivery.Pending {
	var show []delivery.Pending
	inBatch := newSeenSet(e.dupWindow())
	at := map[msgref.Ref]int{} // where in show each message is
	for _, p := range batch {
		if h.Redelivered(p) {
			e.decided(p)
			continue
		}
		if i, ok := at[refOf(p.Mail)]; ok {
			show[i].Msg, show[i].Wire = p.Msg, p.Wire
			e.decided(p)
			continue
		}
		if seen.dup(p) || inBatch.dup(p) {
			// Not for a copy of one still to be shown: marking that one records the timestamp, and if its delivery fails its
			// redelivery must not be taken for a copy.
			if _, ok := inBatch.m[p.Key].tss[p.Ts]; !ok {
				seen.leave(p)
			}
			inBatch.leave(p)
			if e.mayAck(p) {
				// A copy at another sequence is recorded before it is acked, so a shell does not take it for mail kept. A
				// redelivery of a sequence shown is not: that sequence was delivered.
				if !seen.shownSeq(p) && e.cfg.StateDir != "" {
					if err := e.recordDropped(p.Mail.Seq); err != nil {
						e.log.Printf("#%d: dropped duplicate not recorded, left unacknowledged: %v", p.Mail.Seq, err)
						e.waking.Done(refOf(p.Mail))
						continue
					}
				}
				e.decided(p)
				_ = p.Msg.Ack()
			} else {
				_ = p.Msg.Nak() // the lease is gone: the holder's consumer is redelivered it, nothing is acked here
			}
			e.waking.Done(refOf(p.Mail))
			continue
		}
		e.decided(p)
		inBatch.Mark(p)
		at[refOf(p.Mail)] = len(show)
		show = append(show, p)
	}
	return show
}

// Send mails text to endpoint to, signed by this endpoint, and returns the
// recipient-inbox sequence from the stream's acknowledgement.
func (e *Endpoint) Send(ctx context.Context, to, text string, inReplyTo uint64) (uint64, error) {
	return e.SendWith(ctx, to, text, SendOptions{InReplyTo: inReplyTo})
}

// SendOptions are a send's optional parts.
type SendOptions struct {
	InReplyTo uint64 // the #seq this answers; sent signed, so a recipient can show it
	// Via is a message of the sender's own inbox (a stream sequence) this one relays or quotes. SendDetailed reads it,
	// names its sender as the origin and sends the declaration signed (Mash-Via); the send fails when there is no such
	// message. Zero is none.
	Via    uint64
	Urgent bool      // wake the recipient's session at once, not after its idle wait
	Kind   kind.Kind // what the sender wants of the recipient; the zero value is task
	// ID is an idempotency key: sends from one endpoint to one recipient with the same ID are one message within the
	// stream's duplicate window. Empty means a fresh random key, which a timed-out send reports so it can be retried.
	ID string
}

// SendResult is what the stream acknowledged.
type SendResult struct {
	Seq       uint64 // the recipient-inbox sequence; for a duplicate, the original message's
	Duplicate bool   // the stream already held a message with this key and stored nothing new
}

// MaxSendIDLen is the longest idempotency key.
const MaxSendIDLen = 128

// ValidateSendID checks an idempotency key: 1 to MaxSendIDLen printable ASCII characters, no spaces.
func ValidateSendID(id string) error {
	if id == "" || len(id) > MaxSendIDLen {
		return fmt.Errorf("mash: send id must be 1 to %d characters, got %d", MaxSendIDLen, len(id))
	}
	for _, r := range id {
		if r < 0x21 || r > 0x7e {
			return fmt.Errorf("mash: send id %s must be printable ASCII with no spaces", echo.Quote(id))
		}
	}
	return nil
}

// SendNonce is the nonce (and Nats-Msg-Id) of a send with an idempotency key: 32 hex characters of a SHA-256 over
// the sender, recipient and key, each length-prefixed so the fields cannot run together. It satisfies the SAP nonce
// syntax ([A-Za-z0-9_-]{1,64}). Equal inputs give the same value; different senders or recipients never share one.
func SendNonce(sender, to, id string) string {
	h := sha256.New()
	h.Write([]byte("mash-send-id-v1\n"))
	for _, f := range []string{sender, to, id} {
		fmt.Fprintf(h, "%d:%s\n", len(f), f)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// SendTimeoutError is a send whose acknowledgement did not arrive: the message may or may not have been stored.
// Sending again with Key as the ID within the stream's duplicate window stores it at most once; after the window a
// retry may store a second copy.
type SendTimeoutError struct {
	To  string
	Key string
	Err error
	// Ambiguous is set when a permission violation on the subject was seen while several sends were in flight, so
	// it could not be attributed to this one.
	Ambiguous bool
}

func (e *SendTimeoutError) Error() string {
	return fmt.Sprintf("mash: send to %s timed out; the message may or may not have been delivered. "+
		"Retry with --id %s (the send tool's id) within %s to send it at most once; after that a retry may store a second copy. (%v)",
		sap.Display(e.To), e.Key, DuplicateWindowText(), e.Err) + e.ambiguousClause()
}

func (e *SendTimeoutError) ambiguousClause() string {
	if !e.Ambiguous {
		return ""
	}
	return "; a permission violation on this subject was seen while several sends were in flight, so it could not be attributed (mashctl endpoint permissions ADDRESS shows what an endpoint may publish)"
}

// DuplicateWindowText is the inbox stream's duplicate window in words ("2 minutes"), for messages and docs.
func DuplicateWindowText() string {
	d := store.InboxDuplicateWindow
	if d%time.Minute == 0 {
		n := int(d / time.Minute)
		if n == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", n)
	}
	return d.String()
}

func (e *SendTimeoutError) Unwrap() error { return e.Err }

// NewSendKey is a fresh random key, as SendDetailed makes one for a send without SendOptions.ID.
func NewSendKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// SendWith is Send with options.
func (e *Endpoint) SendWith(ctx context.Context, to, text string, o SendOptions) (uint64, error) {
	r, err := e.SendDetailed(ctx, to, text, o)
	return r.Seq, err
}

// CheckRecipient is what the name rule says of a send to to, as SendDetailed asks first; it needs no server.
func (e *Endpoint) CheckRecipient(to string) error {
	if err := e.checkSelf(pointSendSender); err != nil {
		return err
	}
	return e.checkKey(pointSendRecipient, sap.KeyOf(to))
}

// SendDetailed is SendWith that also reports a duplicate. Every send carries an idempotency key, the caller's (o.ID)
// or a random one; the message's nonce and Nats-Msg-Id derive from it, so a retry with the key is dropped by the
// stream. When the acknowledgement times out the error is a *SendTimeoutError naming the key.
func (e *Endpoint) SendDetailed(ctx context.Context, to, text string, o SendOptions) (SendResult, error) {
	to = sap.KeyOf(to) // the dotted owner.group.instance names the same recipient as its flat key
	// The name rule comes first: before the inbox or the directory is read, and nothing is dropped silently.
	if err := e.CheckRecipient(to); err != nil {
		return SendResult{}, err
	}
	inReplyTo := o.InReplyTo
	var viaOrigin string
	if o.Via > 0 {
		var err error
		if viaOrigin, err = e.viaOrigin(ctx, o.Via); err != nil {
			return SendResult{}, err
		}
	}
	key := o.ID
	if key != "" {
		if err := ValidateSendID(key); err != nil {
			return SendResult{}, err
		}
	}
	rec, err := e.lookup(ctx, to)
	if err != nil {
		return SendResult{}, err
	}
	k, err := kind.Parse(string(o.Kind))
	if err != nil {
		return SendResult{}, fmt.Errorf("mash: %w", err)
	}
	data := []byte(text)
	if len(data) == 0 {
		return SendResult{}, errors.New("mash: empty message")
	}
	if key == "" {
		if key, err = NewSendKey(); err != nil {
			return SendResult{}, err
		}
	}
	h, err := e.sid.Sign(rec.MailSubject, data, e.key, time.Now(), SendNonce(e.key, to, key))
	if err != nil {
		return SendResult{}, notSent(err) // TO-8: nothing is sent
	}
	msg := nats.NewMsg(rec.MailSubject)
	msg.Data = data
	msg.Header.Set(sap.HeaderName, h.Encode())
	msg.Header.Set(jetstream.MsgIDHeader, h.Nonce)
	if iv, err := e.id.SignInstance(h, e.instance); err == nil {
		msg.Header.Set(InstanceHeader, iv)
	}
	if inReplyTo > 0 {
		v, err := e.id.SignInReplyTo(h, inReplyTo)
		if err != nil {
			return SendResult{}, err
		}
		msg.Header.Set(InReplyToHeader, v)
	}
	if o.Via > 0 {
		v, err := e.id.SignVia(h, viaOrigin, o.Via)
		if err != nil {
			return SendResult{}, err
		}
		msg.Header.Set(ViaHeader, v)
	}
	msg.Header.Set(KindHeader, string(k))
	if o.Urgent {
		u, err := e.id.SignUrgent(h)
		if err != nil {
			return SendResult{}, err
		}
		msg.Header.Set(UrgentHeader, u)
	}
	if size := len(data) + headerSize(msg.Header); size > sendLimit(e.nc) {
		if limit := int(e.nc.MaxPayload()); limit > 0 && limit < store.MaxMsgSize {
			return SendResult{}, &TooLargeError{Size: size, Limit: limit, ServerMax: true}
		}
		return SendResult{}, &TooLargeError{Size: size, Limit: store.MaxMsgSize}
	}
	// A publish the server refuses by permissions gets no reply, only a violation on the connection's error handler
	// (refusal.go). Register for the subject first, publish in a goroutine, and take whichever comes first: the ack,
	// a refusal, or the caller's deadline (which PublishMsg itself honours through pctx).
	// After a send on this subject ended unsettled, first order any violation it left in flight ahead of this send;
	// when that cannot be done this send cannot be attributed a definite refusal.
	refused, release, err := e.refusals.begin(ctx, msg.Subject)
	if err != nil {
		// Nothing was published: the caller's deadline ended while another send's barrier ran.
		return SendResult{}, &SendTimeoutError{To: to, Key: key, Err: err}
	}
	settled := true
	defer func() { release(settled) }()
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type published struct {
		ack *jetstream.PubAck
		err error
	}
	done := make(chan published, 1)
	go func() {
		a, err := e.js.PublishMsg(pctx, msg)
		done <- published{a, err}
	}()
	var ack *jetstream.PubAck
	select {
	case p := <-done:
		ack, err = p.ack, p.err
	case <-refused:
		// Matching is by subject only, so a violation raised for another send to this subject could land while
		// ours was acked. Prefer an ack that is already here.
		select {
		case p := <-done:
			ack, err = p.ack, p.err
			if err != nil {
				return SendResult{}, &RefusedError{To: to, Subject: msg.Subject, Key: key}
			}
		default:
			return SendResult{}, &RefusedError{To: to, Subject: msg.Subject, Key: key}
		}
	}
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout) {
			settled = false
			e.refusals.markDirty(msg.Subject)
			return SendResult{}, &SendTimeoutError{To: to, Key: key, Err: err, Ambiguous: e.refusals.sawAmbiguous(msg.Subject)}
		}
		// A suspended recipient's inbox stream takes no subject its senders can reach (ADR 0057), so no stream answers
		// the publish. A deleted inbox or an unavailable inbox server looks the same to the sender.
		if errors.Is(err, jetstream.ErrNoStreamResponse) || errors.Is(err, nats.ErrNoResponders) {
			return SendResult{}, &RecipientSuspendedError{To: sap.Display(to), Err: err}
		}
		return SendResult{}, &PublishError{To: sap.Display(to), Key: key, Err: err}
	}
	e.noteAsked(to, ack.Sequence, k)
	if !ack.Duplicate {
		e.relaySent(to, o.Via, viaOrigin)
	}
	return SendResult{Seq: ack.Sequence, Duplicate: ack.Duplicate}, nil
}

// RelayOriginError is a relay whose original cannot be used. Cause is why reading it failed; nil: it was read and names
// no sender. Cause is not unwrapped, so the commands treat the error as before.
type RelayOriginError struct {
	Seq   uint64
	Cause error
}

func (e *RelayOriginError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("mash: no message #%d in your inbox to relay", e.Seq)
	}
	return fmt.Sprintf("mash: message #%d names no sender that can be declared as the origin of a relay", e.Seq)
}

// TooLargeError is a mail that is over the size limit, headers included. ServerMax: the limit is the server's
// max_payload, below mash's own.
type TooLargeError struct {
	Size, Limit int
	ServerMax   bool
}

func (e *TooLargeError) Error() string {
	if e.ServerMax {
		return fmt.Sprintf("mash: message is %d bytes with headers; this server accepts at most %d (its max_payload). "+
			"Send a smaller message or put the content in a file and send the path.", e.Size, e.Limit)
	}
	return fmt.Sprintf("mash: message is %d bytes with headers; the limit is %d", e.Size, e.Limit)
}

// PublishError is a publish that failed otherwise than by time, refusal or a suspended recipient. Whether the mail is
// stored depends on Err.
type PublishError struct {
	To, Key string
	Err     error
}

func (e *PublishError) Error() string { return fmt.Sprintf("mash: send to %s: %v", e.To, e.Err) }
func (e *PublishError) Unwrap() error { return e.Err }

// viaOrigin names the sender of message seq of this endpoint's own inbox, for a Mash-Via declaration. The original need
// not be verified (relaying unverified mail is still worth declaring), but it must exist and its sender name must be a
// valid endpoint name: a claimed name that is not one is never put into a signed declaration.
func (e *Endpoint) viaOrigin(ctx context.Context, seq uint64) (string, error) {
	s, err := e.inbox(ctx)
	if err != nil {
		return "", err
	}
	raw, err := storedmsg.Get(ctx, e.nc, s, seq, "")
	if errors.Is(err, storedmsg.ErrHidden) {
		return "", &RelayOriginError{Seq: seq}
	}
	if err != nil {
		return "", &RelayOriginError{Seq: seq, Cause: err}
	}
	h, trust := sapsdk.VerifyStored(raw.Header.Values(sap.HeaderName), raw.Subject, raw.Data)
	if !e.isMail(raw) || trust == sap.TrustForged || trust == sap.TrustMalformed || trust == sap.TrustAbsent || !validDirectoryKey(h.Name) {
		return "", &RelayOriginError{Seq: seq}
	}
	return h.Name, nil
}

// sendLimit is the largest message, headers included, a send may be: mash's own cap, or the connected server's
// max_payload (from its INFO) when that is smaller. Hosted servers cap it below 1 MiB (Synadia's free tier: 512 KiB),
// and the client would otherwise fail a send between the two with a bare "maximum payload exceeded".
func sendLimit(nc *nats.Conn) int {
	if mp := int(nc.MaxPayload()); mp > 0 && mp < store.MaxMsgSize {
		return mp
	}
	return store.MaxMsgSize
}

func headerSize(h nats.Header) int {
	n := len("NATS/1.0\r\n\r\n")
	for k, vs := range h {
		for _, v := range vs {
			n += len(k) + 2 + len(v) + 2
		}
	}
	return n
}

// ownerOf is a sender's owner from the live directory copy, "" when it is not there: the channel line shows such a
// sender whole (render.Sender). It never reads the store: delivery does not wait on it.
func (e *Endpoint) ownerOf(name string) string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.dir[name].Owner
}

// lookup resolves a name through the directory (the live copy, else a read).
func (e *Endpoint) lookup(ctx context.Context, name string) (store.Record, error) {
	// A recipient may be written dotted, owner.group.instance.
	name = sap.KeyOf(name)
	if err := e.checkKey(pointLookup, name); err != nil { // before the directory is read: a gone record gets the rule, not "not found"
		return store.Record{}, err
	}
	if _, err := parseRecipient(name); err != nil {
		return store.Record{}, err
	}
	e.mu.RLock()
	rec, ok := e.dir[name]
	e.mu.RUnlock()
	if ok {
		return rec, nil
	}
	rec, err := e.getRecordChecked(ctx, name)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted) {
			return store.Record{}, &NoEndpointError{Name: sap.Display(name)}
		}
		return store.Record{}, fmt.Errorf("mash: looking up %q: %w", sap.Display(name), err)
	}
	return rec, nil
}

// RecipientSuspendedError is the error for a send to an endpoint whose inbox takes no mail: no stream answered the
// publish, which is how a suspended endpoint (mashctl endpoint suspend) looks to its senders.
type RecipientSuspendedError struct {
	To  string // the recipient's address
	Err error  // what the publish returned
}

func (e *RecipientSuspendedError) Error() string {
	return fmt.Sprintf("mash: send to %s: %v", e.To, e.Err)
}
func (e *RecipientSuspendedError) Unwrap() error { return e.Err }

// NoEndpointError is the error for a recipient that is not in the directory.
type NoEndpointError struct{ Name string }

func (e *NoEndpointError) Error() string {
	return fmt.Sprintf("mash: no endpoint named %q (see who)", e.Name)
}

// inbox is this endpoint's inbox stream with its info as of now: the one the first wave of a one-shot client read, else
// one read now. The stream's CachedInfo is that info.
func (e *Endpoint) inbox(ctx context.Context) (jetstream.Stream, error) {
	s, err, ok := e.pre.takeInbox()
	if !ok {
		s, err = e.js.Stream(ctx, e.ident.InboxStream())
	}
	if err != nil {
		return nil, fmt.Errorf("mash: inbox: %w", err)
	}
	id := streamIdentity(s.CachedInfo())
	e.inboxID.Store(&id)
	return s, nil
}

func (e *Endpoint) toMail(raw *jetstream.RawStreamMsg) (render.Mail, bool) {
	return e.toMailWith(raw, e.refusedSnapshot())
}

// judgingFloor is the floor markJudging records, read only when a list is built fresh: 0 for an empty stream (no
// round trip at the first start), else the inbox consumer's ack floor (0 when there is no consumer yet: nothing is
// acked). When that cannot be read it is the stream's last sequence at bind (higher hides more), and with no stream
// info the highest sequence, which vouches for nothing.
func (e *Endpoint) judgingFloor(ctx context.Context) uint64 {
	info := e.bindInfo.Load()
	if info != nil && info.State.LastSeq == 0 {
		return 0
	}
	cons, err := e.js.Consumer(ctx, e.ident.InboxStream(), store.Consumer)
	if err == nil {
		if ci := cons.CachedInfo(); ci != nil {
			return ci.AckFloor.Stream
		}
	} else if errors.Is(err, jetstream.ErrConsumerNotFound) {
		return 0
	}
	if info != nil {
		return info.State.LastSeq
	}
	return math.MaxUint64
}

// inboxAckFloor reads the inbox consumer's ack floor now: 0 when there is no consumer or it cannot be read, which
// leaves every message above the floor (not yet judged by serve).
func (e *Endpoint) inboxAckFloor(ctx context.Context) uint64 {
	cons, err := e.js.Consumer(ctx, e.ident.InboxStream(), store.Consumer)
	if err != nil {
		return 0
	}
	ci := cons.CachedInfo() // the lookup above just fetched it: one round trip
	if ci == nil {
		return 0
	}
	return ci.AckFloor.Stream
}

// toMailWith is toMail with the refused-sequences file already read (refusedSnapshot), for a reader of many messages.
func (e *Endpoint) toMailWith(raw *jetstream.RawStreamMsg, refused refusedSnap) (render.Mail, bool) {
	if !e.isMail(raw) { // before anything in it is believed: not its signature, and not a credential
		return render.Mail{Seq: raw.Sequence, From: "?", Trust: sap.TrustForged, At: raw.Time}, false
	}
	if len(raw.Header.Values(CredentialHeader)) > 0 {
		// A credential delivery is mash's own entry, whatever its sender header says and never with its JWT body
		// (ADR 0218): the sender's trust label is not an input, so it is not classified or refused on it.
		return e.credentialMail(raw), true
	}
	from, trust, h, ok := e.classify(raw.Subject, raw.Header.Values(sap.HeaderName), raw.Data, raw.Time)
	if !ok {
		return render.Mail{Seq: raw.Sequence, From: "?", Trust: trust, At: raw.Time}, false
	}
	if id := e.inboxID.Load(); id != nil && refused.has(raw.Sequence, *id) { // refused earlier: stays refused
		return render.Mail{Seq: raw.Sequence, From: from, Trust: trust, At: raw.Time}, false
	}
	if trust == sap.TrustUnknownSigner && e.refuses(trust) && refused.judgedAndKept(raw.Sequence, e.inboxID.Load()) {
		// Serve already judged this message when it arrived (acknowledged, not in the refused sidecar), so it was shown
		// as it came; its signer has since left the directory. Shown as unknown-signer: information, not instructions.
	} else if e.refuses(trust) && !e.shownAtShell(raw.Sequence) { // stored, but not shown: serve counted and dropped it (refuse.go)
		return render.Mail{Seq: raw.Sequence, From: from, Trust: trust, At: raw.Time}, false
	}
	replyTo, via := senderMarks(raw.Header, trust, h)
	via, _ = e.viaAllowed(via) // dropped here too; the serve path logs it
	return render.Mail{Seq: raw.Sequence, From: from, Trust: trust, At: raw.Time, Body: raw.Data, ReplyTo: replyTo, Via: via,
		Instance: senderInstance(raw.Header, trust, h), Owner: e.ownerOf(from),
		Urgent: trust == sap.TrustVerified && sap.VerifyUrgent(raw.Header.Get(UrgentHeader), h),
		Kind:   kind.Of(raw.Header.Get(KindHeader))}, true
}

// InboxState is what the server holds for this endpoint's inbox as of now: how many messages, how many of them have
// not reached the session, and how long the oldest of those has waited.
type InboxState struct {
	// Total is every message the inbox holds.
	Total int
	// Waiting is the messages the session has not been told of: the inbox consumer's pending and unacknowledged.
	Waiting int
	// AckFloor is the stream sequence up to which every message is acknowledged. A message above it is new (a message
	// acknowledged out of order above it, such as one read by the tool while an earlier one is still held, shows as new
	// until the floor passes it: the server does not list which messages it has acknowledged).
	AckFloor uint64
	// OldestWaiting is when the oldest waiting message was stored; zero when none is waiting.
	OldestWaiting time.Time
}

// InboxQuery selects the messages ReadInbox lists: those above After (the first Limit of them, oldest first) when After is
// positive or FromStart is set (After given, even at 0) or, otherwise, the newest Limit; with OnlyNew only those the session has not been told of.
type InboxQuery struct {
	OnlyNew bool
	After   uint64
	Limit   int
	// FromStart: After was given, even at 0: list the first Limit messages above it, oldest first.
	FromStart bool
}

// InboxRead is one reading of the inbox: the server's counts, the messages the query lists (oldest first) and how many
// of the waiting messages are urgent.
type InboxRead struct {
	State InboxState
	Mail  []render.Mail
	// NewUrgent is how many waiting messages are urgent, among those the counting pass read: all of them unless Partial.
	NewUrgent int
	// Partial is set when the counting pass stopped at its cap (countMaxMsgs, countMaxBytes) with waiting messages
	// unread, or failed part way. State.Total and State.Waiting are then the server's numbers less the dropped
	// messages found so far (upper bounds), NewUrgent is the count in the part read (a lower bound) and OldestWaiting
	// is the oldest waiting message read. The count is then not exact, and the commands say so (#958).
	Partial bool
	// PartialBy is what stopped the pass, "messages" or "bytes", and PartialAt the cap that was reached; both are zero
	// unless the pass stopped at the cap (not when it failed).
	PartialBy string
	PartialAt int
	// AckedOutOfOrder is set when a complete pass found that some message above the acknowledged floor is already
	// acknowledged (#1399): the urgent count may include mail acknowledged out of order, so it is an upper bound. The
	// waiting count is the server's own and stays exact. It is not Partial: nothing was cut short.
	AckedOutOfOrder bool
	// Refused is how many refused messages (malformed and not verified, one count each) the stream still holds; they are
	// in State.Total and are listed as refused entries with no body (REQ-006).
	Refused int

	dropped      map[uint64]bool // sequences the pass read and left out (sender no longer verified, say)
	shownWaiting int             // waiting messages the pass read and kept: what the counts are at least
}

// countBatch is how many messages the counting pass of ReadInbox reads before it judges them and lets go of their
// bodies (a body can be a mebibyte).
const countBatch = 128

// countBodyMax is the largest body a message can have; a batch is no bigger than the byte cap left can hold of them,
// so the bytes read pass the cap by at most one body.
const countBodyMax = 1 << 20

// The cap of the counting pass of ReadInbox (the listed page is read outside it): the pass stops after this many
// messages or this many bytes of bodies, whichever comes first (the batches shrink near the byte cap, so the
// bytes pass it by at most one body). A never-read message at the acknowledged floor keeps the whole backlog waiting; the cost of a read
// is still bounded (REQ-012). Variables so that tests can lower them.
var (
	countMaxMsgs  = 1000
	countMaxBytes = 32 << 20
)

// SetCountCaps lowers the cap of the counting pass and returns the function that puts it back. For tests of the
// commands that print the count, which cannot reach the variables.
func SetCountCaps(msgs, bytes int) (restore func()) {
	om, ob := countMaxMsgs, countMaxBytes
	countMaxMsgs, countMaxBytes = msgs, bytes
	return func() { countMaxMsgs, countMaxBytes = om, ob }
}

// ReadInbox reads the inbox consumer and stream, and the messages the query lists, in one bounded pass: the listed
// messages are read, then the waiting ones oldest first from the acknowledged floor, a batch at a time, up to the cap
// (countMaxMsgs messages or countMaxBytes of bodies). The totals, the waiting count, the urgent count and the oldest
// waiting time are all taken from that pass, leaving out mail the list leaves out. Past the cap the read is Partial
// (see InboxRead). mash serve's backlog wake counts with this same read. An endpoint with no consumer yet has
// acknowledged nothing: every message is waiting.
//
// "Urgent" is counted above the acknowledged floor, which is not the set of unacknowledged messages: urgent mail
// acknowledged out of order (above the floor, already acked) is still counted in NewUrgent. The server says which
// messages are acknowledged only up to the floor, so the read cannot tell which; it can tell that some are, and then
// sets AckedOutOfOrder (the urgent count is an upper bound; the waiting count is the server's own and stays exact).
func (e *Endpoint) ReadInbox(ctx context.Context, q InboxQuery) (InboxRead, error) {
	r, err := e.readInbox(ctx, q)
	if err != nil {
		return InboxRead{}, err
	}
	return r, nil
}

// readInbox is ReadInbox, but an error that stops the counting pass part way comes back with the Partial read so far
// (the backlog wake decides on it); any other error comes back with an empty one.
func (e *Endpoint) readInbox(ctx context.Context, q InboxQuery) (InboxRead, error) {
	s, err := e.inbox(ctx)
	if err != nil {
		return InboxRead{}, err
	}
	info := s.CachedInfo()
	first, last := info.State.FirstSeq, info.State.LastSeq
	// The stream keeps the refused mail it stored: the total counts it, and it is not waiting (it is never delivered).
	classes := e.refusedClasses(streamIdentity(info), first, last)
	shown := int(info.State.Msgs)
	st := InboxState{Total: shown, Waiting: max(shown-len(classes), 0)}
	cons, err, ok := e.pre.takeConsumer()
	if !ok {
		cons, err = e.js.Consumer(ctx, e.ident.InboxStream(), store.Consumer)
	}
	switch {
	case errors.Is(err, jetstream.ErrConsumerNotFound):
	case err != nil:
		return InboxRead{}, fmt.Errorf("mash: inbox consumer: %w", err)
	default:
		ci := cons.CachedInfo()
		st.Waiting = int(ci.NumPending) + ci.NumAckPending
		st.AckFloor = ci.AckFloor.Stream
		// The consumer counts refused mail it has not yet delivered as pending, but a refused message is never shown
		// as waiting. One at or below the delivered mark was handed to serve, which acknowledges it once recorded
		// (possibly out of order, above the floor): the server no longer counts it, so it is not taken off again.
		for seq := range classes {
			if seq > ci.Delivered.Stream {
				st.Waiting--
			}
		}
	}
	if st.Waiting < 0 {
		st.Waiting = 0
	}
	out := InboxRead{State: st, Refused: len(classes)}

	// The sequences to read: what the query lists (in the order it takes them), the newest waiting ones, and the oldest.
	var listSeqs seqRange
	floor := uint64(0)
	if q.OnlyNew {
		floor = st.AckFloor
	}
	if q.After > 0 || q.FromStart {
		listSeqs = seqsUp(max(q.After+1, floor+1, first), last)
	} else {
		listSeqs = seqsDown(last, max(first, floor+1))
	}
	lower := max(st.AckFloor+1, first) // the oldest sequence that can be waiting
	counting := st.Waiting > 0 && lower <= last
	firstBatch := listSeqs.take(q.Limit) // listSeqs is now what follows the first batch
	listed := map[uint64]bool{}
	for _, n := range firstBatch {
		listed[n] = true
	}
	// The listed messages are read first (outside the cap), then the waiting ones oldest first, a batch at a time (many
	// requests in flight, each batch's bodies dropped before the next), until the cap (countMaxMsgs, countMaxBytes).
	mails := map[uint64]render.Mail{} // the listed ones only
	// A message read that toMail drops (its sender is no longer verified, say) is not shown, so it is not counted. One
	// already recorded as refused is out of the total (refusedStored); any other is taken off here, and off the
	// waiting count when it is above the acknowledged floor (the same approximation as "new"). Every message the pass
	// reads is judged so; an older waiting one past the cap is not read, and stays counted.
	dropped := map[uint64]bool{}
	out.dropped = dropped
	id := e.inboxID.Load()
	var refused refusedSnap // read once per batch below (scan), not once per message: a refusal serve records mid-pass is seen by the next batch
	drop := func(n uint64) {
		dropped[n] = true
		if id != nil && refused.has(n, *id) {
			return
		}
		out.State.Total = max(out.State.Total-1, 0)
		if n > st.AckFloor {
			out.State.Waiting = max(out.State.Waiting-1, 0)
		}
	}
	var oldest time.Time
	var oldestSeq uint64
	// scan reads seqs a batch at a time and judges them; it returns the bytes of the bodies read.
	scan := func(seqs []uint64) (int, error) {
		bytes := 0
		for len(seqs) > 0 {
			batch := seqs[:min(len(seqs), countBatch)]
			seqs = seqs[len(batch):]
			refused = e.refusedSnapshot()
			refused.floor = st.AckFloor
			raws := make([]*jetstream.RawStreamMsg, len(batch))
			errs := make([]error, len(batch))
			parallel(len(batch), fetchConcurrency, func(i int) { raws[i], errs[i] = storedmsg.Get(ctx, e.nc, s, batch[i], "") })
			var read []*jetstream.RawStreamMsg
			for i, n := range batch {
				switch {
				case errs[i] == nil:
					if _, isRefused := classes[n]; !isRefused { // a refused message's sender is never looked up
						read = append(read, raws[i])
					}
					bytes += len(raws[i].Data)
				case errors.Is(errs[i], jetstream.ErrMsgNotFound):
				case errors.Is(errs[i], storedmsg.ErrHidden): // judged below, by its number alone
				default:
					return bytes, fmt.Errorf("mash: inbox: read #%s: %w", FormatMsgRef(MsgRef{Seq: n}), errs[i])
				}
			}
			if err := e.loadSenders(ctx, read); err != nil {
				return bytes, fmt.Errorf("mash: inbox: %w", err)
			}
			for i, n := range batch {
				hidden := errors.Is(errs[i], storedmsg.ErrHidden)
				if raws[i] == nil && !hidden {
					continue
				}
				if class, isRefused := classes[n]; isRefused { // listed, never delivered, never new
					if listed[n] && !q.OnlyNew { // a refused message is never new, so --new does not list it
						mails[n] = e.refusedMail(n, raws[i], class)
					}
					continue
				}
				if hidden {
					drop(n)
					continue
				}
				m, ok := e.toMailWith(raws[i], refused)
				if !ok {
					drop(n)
					continue
				}
				if listed[n] {
					mails[n] = m
				}
				if n > st.AckFloor {
					out.shownWaiting++
					if m.Urgent {
						out.NewUrgent++
					}
				}
				if n >= lower && (oldestSeq == 0 || n < oldestSeq) {
					oldest, oldestSeq = raws[i].Time, n
				}
			}
		}
		return bytes, nil
	}
	finish := func() {
		if out.State.Waiting > 0 {
			out.State.OldestWaiting = oldest
		} else {
			out.NewUrgent, out.shownWaiting = 0, 0
		}
	}
	fail := func(err error) (InboxRead, error) { // the read so far goes back with the error (the wake decides on it)
		out.Partial = true
		finish()
		return out, err
	}
	if _, err := scan(firstBatch); err != nil {
		return fail(err)
	}
	if counting {
		scanned, bytes := 0, 0
		for n := lower; n <= last; {
			if scanned >= countMaxMsgs || bytes >= countMaxBytes {
				// Is anything but the listed left unread? (counted, not walked: the span is not bounded.)
				listedAbove := uint64(0)
				for l := range listed {
					if l >= n {
						listedAbove++
					}
				}
				if n <= last && last-n+1 > listedAbove {
					out.Partial = true
					out.PartialBy, out.PartialAt = "messages", countMaxMsgs
					if scanned < countMaxMsgs {
						out.PartialBy, out.PartialAt = "bytes", countMaxBytes
					}
				}
				break
			}
			var batch []uint64
			for ; n <= last && len(batch) < min(countBatch, countMaxMsgs-scanned, max(1, (countMaxBytes-bytes)/countBodyMax)); n++ {
				if !listed[n] {
					batch = append(batch, n)
				}
			}
			b, err := scan(batch)
			if err != nil {
				return fail(err)
			}
			scanned += len(batch)
			bytes += b
		}
	}
	for _, n := range firstBatch {
		if m, ok := mails[n]; ok {
			out.Mail = append(out.Mail, m)
		}
	}
	if len(out.Mail) < q.Limit && listSeqs.remaining() > 0 { // gone or forged ones in the way: read on
		more, gone, err := e.collectDropped(ctx, e.getFrom(s), listSeqs, q.Limit-len(out.Mail), classes, q.OnlyNew, st.AckFloor)
		if err != nil {
			return InboxRead{}, err
		}
		out.Mail = append(out.Mail, more...)
		for _, n := range gone { // not shown, so not counted: the same rule as for the pass
			if !dropped[n] { // one the pass read is already counted
				drop(n)
			}
		}
	}
	if q.After == 0 && !q.FromStart {
		sortMail(out.Mail)
	}
	finish()
	// More shown messages above the floor than the server holds waiting: some are acknowledged out of order.
	out.AckedOutOfOrder = !out.Partial && out.shownWaiting > out.State.Waiting
	return out, nil
}

// Read returns message seq from this endpoint's inbox.
func (e *Endpoint) Read(ctx context.Context, seq uint64) (render.Mail, error) {
	return e.ReadRef(ctx, MsgRef{Seq: seq})
}

// NoMessageError is the error of a read of a message the inbox does not hold (never stored, expired or dropped).
type NoMessageError struct {
	Seq      uint64
	Endpoint string
}

func (e *NoMessageError) Error() string {
	return fmt.Sprintf("mash: no message #%d in %s's inbox", e.Seq, e.Endpoint)
}

// ReadRef returns the message r names, of the endpoint's inbox.
func (e *Endpoint) ReadRef(ctx context.Context, r MsgRef) (render.Mail, error) {
	if r.Stream != "" {
		return render.Mail{}, fmt.Errorf("mash: no stream %q on this endpoint", r.Stream)
	}
	s, err := e.inbox(ctx)
	if err != nil {
		return render.Mail{}, err
	}
	if class, ok := e.refusedClassOf(s.CachedInfo(), r.Seq); ok {
		return render.Mail{}, &RefusedMessageError{Seq: r.Seq, Class: class} // refused mail is not there to read
	}
	raw, err := storedmsg.Get(ctx, e.nc, s, r.Seq, "")
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return render.Mail{}, &NoMessageError{Seq: r.Seq, Endpoint: e.Display()}
	}
	if errors.Is(err, storedmsg.ErrHidden) { // serve has not judged it yet
		return render.Mail{}, &RefusedMessageError{Seq: r.Seq, Class: sapsdk.ClassNotVerified}
	}
	if err != nil {
		return render.Mail{}, fmt.Errorf("mash: read #%d: %w", r.Seq, err)
	}
	if err := e.loadSenders(ctx, []*jetstream.RawStreamMsg{raw}); err != nil {
		return render.Mail{}, err
	}
	refused := e.refusedSnapshot()
	refused.floorFn = func() uint64 { return e.inboxAckFloor(ctx) }
	refused.refreshFn = e.refusedSnapshot
	m, ok := e.toMailWith(raw, refused)
	if !ok && e.refuses(m.Trust) && m.Trust != sap.TrustForged && m.Trust != sap.TrustMalformed {
		return render.Mail{}, &RefusedMessageError{Seq: r.Seq}
	}
	if !ok {
		return m, fmt.Errorf("mash: message #%s has a %s sender header and is not shown", FormatMsgRef(r), m.Trust)
	}
	return m, nil
}

// Inbox returns up to limit of the most recent messages in this endpoint's
// inbox, oldest first. Forged mail is skipped.
func (e *Endpoint) Inbox(ctx context.Context, limit int) ([]render.Mail, error) {
	return e.InboxAbove(ctx, 0, limit)
}

// InboxAbove is Inbox for the messages above stream sequence floor only: up to limit of the most recent, oldest first.
func (e *Endpoint) InboxAbove(ctx context.Context, floor uint64, limit int) ([]render.Mail, error) {
	s, err := e.inbox(ctx)
	if err != nil {
		return nil, err
	}
	info := s.CachedInfo()
	out, err := e.collect(ctx, e.getFrom(s), seqsDown(info.State.LastSeq, max(info.State.FirstSeq, floor+1)), limit)
	sortMail(out)
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, err
}

// sortMail orders mail by store time, then stream (primary first), then sequence.
func sortMail(ms []render.Mail) {
	sort.SliceStable(ms, func(i, j int) bool {
		a, b := ms[i], ms[j]
		if !a.At.IsZero() && !b.At.IsZero() && !a.At.Equal(b.At) { // a refused message may have no known time
			return a.At.Before(b.At)
		}
		return refOf(a).Less(refOf(b))
	})
}

// InboxAfter returns up to limit of the messages after seq in this endpoint's
// own (primary) inbox, oldest first: a reader pages forward by passing the last seq it got,
// which the newest-first window of Inbox cannot do once it has fallen behind.
// Forged mail is skipped.
func (e *Endpoint) InboxAfter(ctx context.Context, after uint64, limit int) ([]render.Mail, error) {
	return e.InboxAfterRef(ctx, MsgRef{Seq: after}, limit)
}

// InboxAfterRef is InboxAfter for a message reference.
func (e *Endpoint) InboxAfterRef(ctx context.Context, after MsgRef, limit int) ([]render.Mail, error) {
	if after.Stream != "" {
		return nil, fmt.Errorf("mash: no stream %q on this endpoint", after.Stream)
	}
	s, err := e.inbox(ctx)
	if err != nil {
		return nil, err
	}
	info := s.CachedInfo()
	return e.collect(ctx, e.getFrom(s), seqsUp(max(after.Seq+1, info.State.FirstSeq), info.State.LastSeq), limit)
}

// eventsReadSpan bounds one events read (#2205): at most this many sequences are read, however many of them are gone
// or forged, so one poll cannot read a whole stream to fill a page. It is 4 times 200, the most events one poll may
// return (mcp's maxEventsCap; endpoint does not import mcp), and does not depend on the client's limit, so a poll
// asking for one event still covers 800 sequences.
const eventsReadSpan = 4 * 200

// InboxAfterBounded is InboxAfter for events/poll: it reads at most eventsReadSpan sequences above after. It also
// returns reached, the last sequence the read covered: the stream's last when the read got to the end, else the last
// mail returned or, when the bound was hit first, the last sequence read. A caller continues after reached.
func (e *Endpoint) InboxAfterBounded(ctx context.Context, after uint64, limit int) ([]render.Mail, uint64, error) {
	s, err := e.inbox(ctx)
	if err != nil {
		return nil, 0, err
	}
	info := s.CachedInfo()
	return e.afterBounded(ctx, e.getFrom(s), max(after+1, info.State.FirstSeq), info.State.LastSeq, limit, eventsReadSpan)
}

// afterBounded reads sequences from..last, at most span of them, for up to limit mails.
func (e *Endpoint) afterBounded(ctx context.Context, get getMsg, from, last uint64, limit int, span uint64) ([]render.Mail, uint64, error) {
	if limit <= 0 {
		return nil, from - 1, nil // nothing is read, so nothing is reached
	}
	end := last
	if last >= from && last-from >= span {
		end = from + span - 1
	}
	ms, err := e.collect(ctx, get, seqsUp(from, end), limit)
	if err != nil {
		return ms, 0, err
	}
	reached := end
	if len(ms) >= limit {
		reached = ms[len(ms)-1].Seq
	}
	if reached < from {
		reached = from - 1
	}
	return ms, reached, nil
}

// getMsg reads one stored message by its number, replaceable in tests.
type getMsg func(ctx context.Context, seq uint64) (*jetstream.RawStreamMsg, error)

// getFrom is the getMsg of the inbox stream s.
func (e *Endpoint) getFrom(s jetstream.Stream) getMsg {
	return func(ctx context.Context, seq uint64) (*jetstream.RawStreamMsg, error) {
		return storedmsg.Get(ctx, e.nc, s, seq, "")
	}
}

// isMail reports whether a message storedmsg.Get read is mail of this endpoint's inbox.
func (e *Endpoint) isMail(raw *jetstream.RawStreamMsg) bool {
	return storedmsg.IsMail(e.ident.MailSubject(), raw.Subject, raw.Header)
}

// collect reads seqs in the order given until it has limit messages. A seq
// that is gone (expired or dropped by the stream's limits) is skipped, as is
// forged mail; any other read error ends the listing and is returned, so a
// broken connection is not mistaken for an empty inbox.
func (e *Endpoint) collect(ctx context.Context, get getMsg, seqs seqRange, limit int) ([]render.Mail, error) {
	out, _, err := e.collectFloor(ctx, get, seqs, limit, nil, false, 0, true)
	return out, err
}

// collectDropped is collect that also says which seqs it read and refused (toMail dropped them), for a caller that counts.
// With skipRefused a message recorded as refused is passed over, not listed (--new).
func (e *Endpoint) collectDropped(ctx context.Context, get getMsg, seqs seqRange, limit int, classes map[uint64]string, skipRefused bool, floor uint64) ([]render.Mail, []uint64, error) {
	return e.collectFloor(ctx, get, seqs, limit, classes, skipRefused, floor, false)
}

// collectFloor is collectDropped; with lazyFloor the consumer's ack floor is read when a message needs it (an
// unknown-signer message that is not on the refused list), once per call, as ReadRef reads it: a listing with none
// costs no round trip.
func (e *Endpoint) collectFloor(ctx context.Context, get getMsg, seqs seqRange, limit int, classes map[uint64]string, skipRefused bool, floor uint64, lazyFloor bool) ([]render.Mail, []uint64, error) {
	var lazy func() uint64
	if lazyFloor {
		var once sync.Once
		var val uint64
		lazy = func() uint64 {
			once.Do(func() { val = e.inboxAckFloor(ctx) })
			return val
		}
	}
	var out []render.Mail
	var dropped []uint64 // the seqs read that toMail refused
	// Seqs are read a batch at a time, many requests in flight at once. A batch is no larger than what is still
	// wanted, so the limit is never passed; seqs that turn out to be gone or forged leave the next batch to top up.
	// A batch is judged in the order given, so the result is what a read one seq at a time would have been.
	for seqs.remaining() > 0 && len(out) < limit {
		batch := seqs.take(limit - len(out))
		refused := e.refusedSnapshot() // once per batch, not once per message or per read
		refused.floor = floor
		if lazy != nil {
			refused.floorFn = lazy
			refused.refreshFn = e.refusedSnapshot
		}
		n := len(batch)
		raws := make([]*jetstream.RawStreamMsg, n)
		errs := make([]error, n)
		parallel(n, fetchConcurrency, func(i int) { raws[i], errs[i] = get(ctx, batch[i]) })
		var read []*jetstream.RawStreamMsg
		for i, raw := range raws {
			if _, isRefused := classes[batch[i]]; errs[i] == nil && !isRefused {
				read = append(read, raw)
			}
		}
		if err := e.loadSenders(ctx, read); err != nil {
			return out, dropped, fmt.Errorf("mash: inbox: %w", err)
		}
		for i, seq := range batch {
			if errors.Is(errs[i], jetstream.ErrMsgNotFound) {
				continue
			}
			hidden := errors.Is(errs[i], storedmsg.ErrHidden)
			if errs[i] != nil && !hidden {
				return out, dropped, fmt.Errorf("mash: inbox: read #%s: %w", FormatMsgRef(MsgRef{Seq: seq}), errs[i])
			}
			if class, isRefused := classes[seq]; isRefused {
				if !skipRefused { // a refused message is never new: --new passes skipRefused
					out = append(out, e.refusedMail(seq, raws[i], class))
				}
			} else if hidden {
				dropped = append(dropped, seq)
			} else if m, ok := e.toMailWith(raws[i], refused); ok {
				out = append(out, m)
			} else {
				dropped = append(dropped, seq)
			}
		}
	}
	return out, dropped, nil
}

// seqRange is a run of stream sequences, read lazily: next is the first to yield and end the end bound (inclusive),
// counting down when down is set. It is a few words whatever its span, so allocation and CPU follow the page listed,
// not the span; round trips never grew with the span either. A gap (a gone sequence) costs one read each, as
// collectDropped reads on to fill the page, and the counting pass still reads up to its caps (countMaxMsgs). Its zero
// value is empty.
type seqRange struct {
	next, end uint64
	down      bool
}

// seqsDown is top..bottom, newest first; seqsUp is from..to. Both are empty
// for an empty stream (seq 0) or an empty range.
func seqsDown(top, bottom uint64) seqRange {
	return seqRange{next: top, end: max(bottom, 1), down: true}
}

func seqsUp(from, to uint64) seqRange { return seqRange{next: max(from, 1), end: to} }

// remaining is how many sequences are left to yield.
func (r seqRange) remaining() uint64 {
	switch {
	case r.next == 0:
		return 0
	case r.down && r.next >= r.end:
		return r.next - r.end + 1
	case !r.down && r.next <= r.end:
		return r.end - r.next + 1
	}
	return 0
}

// take yields up to n of the next sequences and steps past them.
func (r *seqRange) take(n int) []uint64 {
	k := int(min(r.remaining(), uint64(max(n, 0))))
	out := make([]uint64, k)
	for i := range out {
		out[i] = r.next
		if r.down {
			r.next--
		} else {
			r.next++
		}
	}
	if k > 0 && r.remaining() == 0 {
		*r = seqRange{}
	}
	return out
}

// deliverBatch is the channel path: show goes out as one event, then is acked (a failed write naks it for redelivery).
func (e *Endpoint) deliverBatch(deliver Deliverer, show []delivery.Pending, seen *seenSet) {
	if show = e.dropUnleased(show); len(show) == 0 {
		return // the lease is gone: nothing is delivered or acked
	}
	mails := make([]render.Mail, len(show))
	seqs := make([]string, len(show))
	for i, p := range show {
		mails[i] = p.Mail
		seqs[i] = FormatMsgRef(refOf(p.Mail))
	}
	text := render.Batch(e.cfg.Name, e.cfg.Owner, mails, e.cfg.BatchMsgs, e.cfg.BatchBytes)
	meta := map[string]string{"to": e.cfg.Name, "count": strconv.Itoa(len(show)), "seqs": strings.Join(seqs, ",")}
	if err := deliver(text, meta); err != nil {
		// Not logged when the program is ending: stderr may be the terminal that blocks, and ending waits for this.
		if !errors.Is(err, context.Canceled) {
			e.log.Printf("delivery failed, will redeliver: %v", err)
		}
		for _, p := range show {
			_ = p.Msg.NakWithDelay(500 * time.Millisecond)
		}
		return
	}
	e.recordDeliveredBatch(show) // the write succeeded and the lease held: record before any ack
	for _, p := range show {
		seen.Mark(p)
		if e.mayAck(p) {
			if err := p.Msg.Ack(); err != nil {
				e.log.Printf("ack #%s: %v", p.Mail.Num(), err)
			}
		}
		e.waking.Done(refOf(p.Mail))
	}
}

// checkDelivered reports whether the delivered message seq is mail of this inbox. The client library may not show all
// headers a message was stored with, and a delivery does not say so; the stored message, read again, does. An error is a
// failed read, which says nothing about the message.
func (e *Endpoint) checkDelivered(ctx context.Context, m jetstream.Msg, seq uint64) (bool, error) {
	if !storedmsg.IsMail(e.ident.MailSubject(), m.Subject(), m.Headers()) {
		return false, nil
	}
	cfg := jetstream.StreamConfig{Name: e.ident.InboxStream(), AllowDirect: true} // as every inbox stream is made
	_, err := storedmsg.GetFrom(ctx, e.nc, cfg, seq, "")
	if errors.Is(err, storedmsg.ErrHidden) {
		return false, nil
	}
	return err == nil, err
}

// refuseMalformedMsg finishes the serve path for a message with a malformed header: the log line, then the record
// (refuseMalformed), then one terminal disposition. A message that could not be recorded is retried, as an unverified
// one is, unless there is no state directory to record in, which waiting cannot mend. Without the lease the new
// holder gets it, so it is nak'd.
func (e *Endpoint) refuseMalformedMsg(m jetstream.Msg, seq uint64, class string) {
	if !e.mayAck(delivery.Pending{}) {
		e.noteJudged(seq, false)
		_ = m.Nak()
		return
	}
	added, err := e.refuseMalformed(seq, class)
	if added {
		e.dropped.Add(1)
	}
	e.noteJudged(seq, err == nil)
	switch {
	case err != nil && e.cfg.StateDir != "":
		_ = m.NakWithDelay(time.Second)
	case e.mayAck(delivery.Pending{}):
		_ = m.Ack()
	default:
		_ = m.Nak()
	}
}
