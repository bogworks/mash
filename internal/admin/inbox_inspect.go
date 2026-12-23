package admin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// InspectSchema is the schema string of the JSON `mashctl endpoint inbox` used to print. It is a contract with the readers of
// that output and changes only when a field is removed or changes meaning.
const InspectSchema = "mash-inbox-inspect@1"

// DefaultInspectLimit is how many messages an inspection returns when no limit is given.
const DefaultInspectLimit = 20

// Delivery states of a stored message, derived only from the consumer's cursors.
const (
	StateAcked       = "acked"                                   // at or below the consumer's ack floor
	StateUndelivered = "undelivered"                             // above the consumer's last delivered stream sequence
	StateAckUnsure   = "delivered-unacked-or-acked-out-of-order" // delivered, above the ack floor: NATS does not say which
)

// InspectLimits are the things an inspection cannot say, in the words the output carries.
var InspectLimits = []string{
	"per-message delivery count and ack time are not kept by JetStream or mash; the consumer's num_redelivered is the aggregate",
	"a message above the consumer's ack floor and at or below its last delivered sequence is delivered and either not acknowledged yet or acknowledged out of order: JetStream does not report acknowledgements above the ack floor",
}

// inspectMaxSignedAge is the age past which a signature made before the message was stored is called stale. It is the
// endpoint's MaxSignedAge (which this package cannot import).
const inspectMaxSignedAge = 5 * time.Minute

// RefusedError is a refusal of an inspection that is the caller's to fix (an unknown endpoint, no stream), as against
// a failure to read the server.
type RefusedError struct {
	Msg string
	// Err is the fact behind the refusal when callers tell it apart (ErrNoInbox, ErrNoEndpoint); nil otherwise.
	Err error
}

func (e *RefusedError) Error() string { return e.Msg }

// Unwrap is the fact behind the refusal.
func (e *RefusedError) Unwrap() error { return e.Err }

// ErrNoInbox is the fact that an endpoint's inbox stream does not exist; errors.Is finds it in the errors of the inbox
// view and of suspend and resume.
var ErrNoInbox = errors.New("no inbox stream")

// ErrNoEndpoint is the fact that an address has no directory record.
var ErrNoEndpoint = errors.New("no endpoint record")

// InboxTarget is the inbox an address names.
type InboxTarget struct {
	Address string // as the caller gave it
	Flat    string // the flat key of the inbox stream that is read
	Stream  string // inbox-<flat>
}

// InspectOptions bound an inspection. From and To are an inclusive stream-sequence range (0 is unset) and Limit caps
// the messages (0 is DefaultInspectLimit). With From set the first Limit messages from it are returned; otherwise the
// last Limit messages up to To (or the last sequence). Either way the result is oldest first.
type InspectOptions struct {
	From, To uint64
	Limit    int
}

// InspectedStream is the stream's own counters.
type InspectedStream struct {
	Name     string
	FirstSeq uint64
	LastSeq  uint64
	Messages uint64
	Bytes    uint64
}

// Cursor is a stream sequence and the consumer sequence that goes with it.
type Cursor struct{ Stream, Consumer uint64 }

// InspectedConsumer is what CONSUMER.INFO says of the `deliver` consumer.
type InspectedConsumer struct {
	Name           string
	AckFloor       Cursor
	Delivered      Cursor
	NumPending     uint64
	NumRedelivered int
	NumAckPending  int
}

// InspectedMessage is one stored message and its delivery state.
type InspectedMessage struct {
	Seq      uint64
	MsgID    string
	Sender   string
	Trust    string
	StoredAt time.Time
	Size     int
	Kind     string
	State    string
	// Reason is the class of a refusal (REQ-017) for a message mash refuses: the class of a malformed header (its Trust
	// stays "malformed"), or "not verified" for mail whose sender could not be proved. Empty for any other message. It
	// is a class name, never header content.
	Reason string
}

// InboxInspection is what InspectInbox read. Consumer is nil when the stream has no `deliver` consumer.
type InboxInspection struct {
	Stream   InspectedStream
	Consumer *InspectedConsumer
	Messages []InspectedMessage
	// Refused is how many of the newest refusedCountCap stored messages mash refuses (a Reason on them), not only the
	// messages listed. Older messages are not counted: see RefusedCapped.
	Refused int
	// RefusedCapped is true when the stream holds stored messages older than the counted ones, so the counts are a floor.
	RefusedCapped bool
	// Malformed is how many of those mashctl itself finds malformed (a header fault); it needs no endpoint setting. The
	// header of `mashctl endpoint inbox` counts these only (ADR 0174, TO-6).
	Malformed int
}

// DeliveryState is the state of the message at stream sequence seq given the consumer (nil when there is none). It is
// derived from the cursors alone.
func DeliveryState(seq uint64, c *InspectedConsumer) string {
	switch {
	case c == nil:
		return StateUndelivered
	case seq <= c.AckFloor.Stream:
		return StateAcked
	case seq > c.Delivered.Stream:
		return StateUndelivered
	}
	return StateAckUnsure
}

// ClampRange is the inclusive range [lo, hi] a request for from..to (0 unset) covers in a stream holding first..last.
// ok is false when nothing of it is in the stream.
func ClampRange(from, to, first, last uint64) (lo, hi uint64, ok bool) {
	if last == 0 || last < first {
		return 0, 0, false
	}
	lo, hi = first, last
	if from > lo {
		lo = from
	}
	if to != 0 && to < hi {
		hi = to
	}
	return lo, hi, lo <= hi
}

// inspectSeqs is the sequences to read, in the order to read them, for a clamped range, a limit and whether the
// range starts at From (read upward) or ends at the top (read downward).
func inspectSeqs(lo, hi uint64, limit int, upward bool) []uint64 {
	n := hi - lo + 1
	if n > uint64(limit) {
		n = uint64(limit)
	}
	out := make([]uint64, 0, n)
	for i := uint64(0); i < n; i++ {
		if upward {
			out = append(out, lo+i)
		} else {
			out = append(out, hi-i)
		}
	}
	return out
}

// parseInboxAddress is the address a string names: the dotted owner.group.instance or the flat key
// owner_group_instance.
func parseInboxAddress(address string) (sap.Address, error) {
	if strings.Contains(address, ".") {
		return sap.ParseAddress(address)
	}
	return sap.AddressFromFlat(address)
}

// ResolveInbox finds the directory record address names and the inbox stream to read. It reads the one directory key
// and nothing else: it lists no keys and creates no consumer.
func (a *Admin) ResolveInbox(ctx context.Context, address string) (InboxTarget, error) {
	addr, err := parseInboxAddress(address)
	if err != nil {
		return InboxTarget{}, &RefusedError{Msg: fmt.Sprintf("mash: inbox %s: %v", config.Clean(address), err)}
	}
	key := addr.Flat()
	if _, err := a.dir(ctx); err != nil {
		return InboxTarget{}, err
	}
	_, err = a.readRecord(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return InboxTarget{}, &RefusedError{Msg: fmt.Sprintf("mash: no endpoint %s in the directory", config.Clean(address)), Err: ErrNoEndpoint}
	}
	if errors.Is(err, ErrDamaged) {
		return InboxTarget{}, &RefusedError{Msg: fmt.Sprintf("mash: directory record %s is not readable: %v", config.Clean(key), err)}
	}
	if err != nil {
		return InboxTarget{}, fmt.Errorf("mash: directory %s: %w", config.Clean(key), err)
	}
	return InboxTarget{Address: address, Flat: key, Stream: addr.InboxStream()}, nil
}

// InspectInbox reads the stored messages of inbox-<flat> of addr and the delivery state of its `deliver` consumer. It uses
// only STREAM.INFO, a direct get by sequence (the stream API's get for a message that hides headers) and CONSUMER.INFO of
// the existing consumer (and directory key reads to name senders), so it changes nothing: it never creates, binds or fetches from a consumer and never acknowledges.
func (a *Admin) InspectInbox(ctx context.Context, addr sap.Address, opts InspectOptions) (*InboxInspection, error) {
	if opts.Limit < 0 {
		return nil, fmt.Errorf("mash: inspect limit %d: must be 1 or more", opts.Limit)
	}
	if opts.Limit == 0 {
		opts.Limit = DefaultInspectLimit
	}
	if opts.From != 0 && opts.To != 0 && opts.From > opts.To {
		return nil, &RefusedError{Msg: fmt.Sprintf("mash: inspect: --from %d is after --to %d", opts.From, opts.To)}
	}
	name := addr.InboxStream()
	s, err := a.js.Stream(ctx, name)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, &RefusedError{Msg: fmt.Sprintf("mash: no inbox stream %s", config.Clean(name)), Err: ErrNoInbox}
	}
	if err != nil {
		return nil, fmt.Errorf("mash: stream %s: %w", config.Clean(name), err)
	}
	// One STREAM.INFO with the deleted sequences, so the pass reads only stored messages and never requests a gap.
	// The API has no range bound for the deleted list, so the server returns all of it: one STREAM.INFO whose list is
	// bounded by the stream's NumDeleted. Inbox streams are consumed with acks and trimmed, so it stays small.
	info, err := s.Info(ctx, jetstream.WithDeletedDetails(true))
	if err != nil {
		return nil, fmt.Errorf("mash: stream %s: %w", config.Clean(name), err)
	}
	st := info.State
	deleted := st.Deleted
	if uint64(len(deleted)) != uint64(st.NumDeleted) {
		deleted = nil // the server did not list them all: probe every sequence, which is correct but slow
	} else {
		deleted = slices.Clone(deleted)
		slices.Sort(deleted)
	}
	out := &InboxInspection{Stream: InspectedStream{Name: name, FirstSeq: st.FirstSeq, LastSeq: st.LastSeq, Messages: st.Msgs, Bytes: st.Bytes}}

	c, err := a.js.Consumer(ctx, name, store.Consumer)
	switch {
	case errors.Is(err, jetstream.ErrConsumerNotFound):
	case err != nil:
		return nil, fmt.Errorf("mash: stream %s consumer: %w", config.Clean(name), err)
	default:
		ci := c.CachedInfo()
		out.Consumer = &InspectedConsumer{Name: ci.Name,
			AckFloor:   Cursor{Stream: ci.AckFloor.Stream, Consumer: ci.AckFloor.Consumer},
			Delivered:  Cursor{Stream: ci.Delivered.Stream, Consumer: ci.Delivered.Consumer},
			NumPending: ci.NumPending, NumRedelivered: ci.NumRedelivered, NumAckPending: ci.NumAckPending}
	}

	lo, hi, ok := ClampRange(opts.From, opts.To, st.FirstSeq, st.LastSeq)
	if st.Msgs == 0 {
		out.Messages = []InspectedMessage{}
		return out, nil
	}
	senders := &senderCache{users: map[string]string{}}
	out.Messages = []InspectedMessage{}
	listed := map[uint64]bool{}
	if ok { // an empty window lists nothing, but the whole stream is still counted
		for _, seq := range inspectSeqs(lo, hi, opts.Limit, opts.From != 0) {
			listed[seq] = true
		}
	}
	// One read-only pass judges every message it reads once. It counts the newest refusedCountCap stored messages (a
	// missing sequence is a gap, not a message, and does not count toward the cap) and judges the listed messages
	// individually wherever they lie. Messages below the counted ones are never added to the counts, and the rest of the stream
	// is not read.
	limit := uint64(refusedCountCap)
	out.RefusedCapped = st.Msgs > limit
	read := func(batch []uint64) ([]*inspected, error) {
		raws := make([]*inspected, len(batch))
		errs := make([]error, len(raws))
		var wg sync.WaitGroup
		sem := make(chan struct{}, inspectConcurrency)
		for i := range raws {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				if inspectReadHook != nil {
					inspectReadHook(batch[i])
				}
				raw, err := storedmsg.Get(ctx, a.nc, s, batch[i], "")
				hidden := errors.Is(err, storedmsg.ErrHidden)
				if hidden { // refused as the endpoint refuses it; read this way its time and size are the server's
					if raw, err = storedmsg.GetStored(ctx, a.nc, name, batch[i], ""); errors.Is(err, storedmsg.ErrHidden) {
						err = nil
					}
				}
				raws[i], errs[i] = &inspected{raw, hidden}, err
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if errors.Is(err, jetstream.ErrMsgNotFound) {
				raws[i] = nil // gone: expired or dropped by a limit
			} else if err != nil {
				return nil, fmt.Errorf("mash: stream %s message %d: %w", config.Clean(name), batch[i], err)
			}
		}
		return raws, nil
	}
	judge := func(seq uint64, raw *inspected, counted bool) {
		sender, trust, reason := a.inspectSender(ctx, senders, addr.MailSubject(), raw)
		if reason != "" && counted {
			out.Refused++
			if trust == "malformed" {
				out.Malformed++
			}
		}
		if !listed[seq] {
			return
		}
		m := InspectedMessage{Seq: raw.Sequence, StoredAt: raw.Time.UTC(), Size: len(raw.Data),
			MsgID: config.Clean(raw.Header.Get(jetstream.MsgIDHeader)), Kind: config.Clean(raw.Header.Get("Mash-Kind")),
			Sender: sender, Trust: trust, Reason: reason}
		if trust == "malformed" {
			m.Kind = "" // a malformed message's headers are the sender's claims, not kept
		}
		if m.Seq == 0 {
			m.Seq = seq
		}
		m.State = DeliveryState(m.Seq, out.Consumer)
		out.Messages = append(out.Messages, m)
	}
	// Walk back from the newest stored message in descending batches of stored sequences until limit are counted, or
	// (when everything stored fits under the cap) until none are left. A batch is never larger than the count still
	// needed, so no message below the counted ones is read here; another batch is read only when a requested
	// sequence turned out to be gone.
	var counted uint64
	batchLo := st.LastSeq + 1
	for counted < limit {
		batch := storedBelow(batchLo-1, st.FirstSeq, deleted, int(min(uint64(inspectBatch), limit-counted)))
		if len(batch) == 0 {
			batchLo = st.FirstSeq
			break
		}
		batchLo = batch[len(batch)-1]
		raws, err := read(batch)
		if err != nil {
			return nil, err
		}
		for i, raw := range raws {
			if raw == nil {
				continue
			}
			if counted < limit {
				counted++
				judge(batch[i], raw, true)
			} else if listed[batch[i]] {
				judge(batch[i], raw, false) // read already: judged individually, not counted
			}
		}
	}
	// listed messages below the counted ones are read individually, not counted
	var seqs []uint64
	for seq := range listed {
		if seq < batchLo {
			seqs = append(seqs, seq)
		}
	}
	slices.Sort(seqs)
	for start := 0; start < len(seqs); start += inspectBatch {
		batch := seqs[start:min(start+inspectBatch, len(seqs))]
		raws, err := read(batch)
		if err != nil {
			return nil, err
		}
		for i, raw := range raws {
			if raw != nil {
				judge(batch[i], raw, false)
			}
		}
	}
	slices.SortFunc(out.Messages, func(x, y InspectedMessage) int { return cmp.Compare(x.Seq, y.Seq) })
	return out, nil
}

// inspectBatch and inspectConcurrency bound the pass: this many messages are read at once, a batch at a time.
const (
	inspectBatch       = 128
	inspectConcurrency = 16
)

// refusedCountCap is how many of the newest stored messages the refused counts cover. A test may lower it.
var refusedCountCap = 1000

// inspected is a stored message, and whether it hides headers (storedmsg.ErrHidden).
type inspected struct {
	*jetstream.RawStreamMsg
	hidden bool
}

// senderCache holds the directory handle and the user key on record for each sender name already looked up.
type senderCache struct {
	kv     jetstream.KeyValue
	failed bool
	users  map[string]string // directory key -> the user key on record ("" when none)
}

// inspectSender names a message's sender and its trust label the way the receiving endpoint does, with the directory
// asked by the signer's own name (one key read) instead of listing it. A signed name that is not a directory key, or
// whose record holds another user key, is unknown-signer.
func (a *Admin) inspectSender(ctx context.Context, cache *senderCache, mailSubject string, raw *inspected) (sender, trust, reason string) {
	if raw.hidden || !storedmsg.IsMail(mailSubject, raw.Subject, raw.Header) { // refused as the endpoint refuses it
		return "?", string(sap.TrustMalformed), sapsdk.ClassNotVerified
	}
	values := raw.Header.Values(sap.HeaderName)
	h, t := sapsdk.VerifyStored(values, raw.Subject, raw.Data)
	trust = string(t)
	if t == sap.TrustMalformed { // a header fault: refused with its class, and the sender is never shown (REQ-017)
		_, class := sapsdk.Classify(raw.Subject, values, raw.Data)
		if class == "" {
			class = sapsdk.ClassUnreadable
		}
		return "?", trust, class
	}
	shown := config.Clean(h.Name)
	notVerified := func(sender, trust string) (string, string, string) { return sender, trust, sapsdk.ClassNotVerified }
	switch t {
	case sap.TrustForged:
		if shown == "" {
			shown = "?"
		}
		return notVerified(shown, trust)
	case sap.TrustClaimed:
		if shown == "" {
			shown = "?"
		}
		return notVerified(shown, trust)
	case sap.TrustAbsent:
		return notVerified("?", trust)
	}
	user, seen := cache.users[h.Name]
	if !seen {
		if h.Name != "" {
			if cache.kv == nil && !cache.failed {
				if kv, err := a.dir(ctx); err == nil {
					cache.kv = kv
				} else {
					cache.failed = true
				}
			}
			if cache.kv != nil {
				if r, err := a.readRecord(ctx, h.Name); err == nil {
					user = r.User
				}
			}
		}
		cache.users[h.Name] = user
	}
	if h.Name == "" || user == "" || user != h.User {
		if shown == "" {
			shown = "?"
		}
		return notVerified(shown, string(sap.TrustUnknownSigner))
	}
	if signed, err := time.Parse(time.RFC3339Nano, h.TS); err == nil {
		if age := raw.Time.Sub(signed); age > inspectMaxSignedAge || age < -sap.LiveSkew {
			return notVerified(shown, string(sap.TrustStale))
		}
	}
	return shown, string(sap.TrustVerified), ""
}

// inspectReadHook, when set by a test, is called before each message read.
var inspectReadHook func(seq uint64)

// storedBelow returns up to n sequences in [first, hi], newest first, skipping the sorted deleted ones.
func storedBelow(hi, first uint64, deleted []uint64, n int) []uint64 {
	var out []uint64
	i := sort.Search(len(deleted), func(j int) bool { return deleted[j] > hi }) - 1
	for seq := hi; len(out) < n && seq >= first && seq > 0; seq-- {
		for i >= 0 && deleted[i] > seq {
			i--
		}
		if i >= 0 && deleted[i] == seq {
			continue
		}
		out = append(out, seq)
	}
	return out
}
