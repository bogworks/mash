// Package policylookback is the look-back reader of the security policy (REQ-008): it answers which sender to receiver
// pairs had mail stored in the last 7 days, from the stored messages of the receivers' inbox streams.
//
// It is switched off: no program imports it, and the release guard refuses it in a released binary (ADR 0129). It
// reads only; it changes no stream and no consumer. Prompts leave no trace in a stream, so they are not seen.
package policylookback

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
)

// Window is how far back a stored message still counts: the 7 days up to now.
const Window = 7 * 24 * time.Hour

const (
	// maxPages is the most pages read from one mailbox (pageSize messages or sequences each).
	maxPages = 50
	// futureSlack is how far past now a stored time may be and still count; a later time is skipped.
	futureSlack = time.Minute
)

// pageSize is how many messages one InspectInbox call asks for. A test may override it.
var pageSize = 200

// Inspector reads the stored messages of an inbox. *admin.Admin satisfies it.
type Inspector interface {
	InspectInbox(ctx context.Context, addr sap.Address, opts admin.InspectOptions) (*admin.InboxInspection, error)
}

// Pair is one sender to receiver pair that had mail stored in the window.
type Pair struct {
	From, To sap.Address
	Count    int       // stored messages, of any kind, from From in To's inbox within the window
	Newest   time.Time // the stored time of the newest of them
}

// Unreadable is a mailbox that could not be read. Err is as InspectInbox gave it.
type Unreadable struct {
	Address sap.Address
	Err     error
}

// Result is what Read found.
type Result struct {
	// Pairs are sorted by From, then To (owner, group, instance in turn).
	Pairs []Pair
	// Unreadable are the mailboxes that could not be read, in the order of the receivers. A mailbox listed here
	// is never counted as zero: its partial counts are discarded and it adds nothing to Pairs or Foreign.
	Unreadable []Unreadable
	// Foreign is how many stored messages in the window came from a sender of another owner, or from a sender that is
	// not a parseable address. They are counted here and not in Pairs.
	Foreign int
	// Unproven is how many stored messages in the window mash marks "not verified" (or refuses): the sender could not
	// be proved, so they are not attributed to a pair. InspectInbox marks them whether or not the endpoint takes
	// unverified mail, so they may have flowed; they are counted here and in neither Pairs nor Foreign.
	Unproven int
	// Capped is true when some mailbox held more stored messages than the read limit (maxPages pages of pageSize). What was read
	// is kept, so every count is a floor.
	Capped bool
}

// Read finds the sender to receiver pairs with mail stored in the 7 days up to now, for each of receivers.
//
// For each receiver it pages backward through the inbox stream, newest messages first, and stops at the first page
// whose oldest message is older than the window, at the start of the stream, or at an empty page. A message counts
// when it was stored within the window (a time more than a minute past now is skipped), mash does not refuse it
// (no Reason), and its sender (the flat directory key InspectInbox gives, or a dotted address) parses as an address of the receiver's own owner. A stored message of any other sender
// counts in Result.Foreign. Sender strings are untrusted and are only parsed, never shown.
//
// A mailbox that cannot be read is listed in Result.Unreadable and counts nothing. Read returns an error only when
// ctx is cancelled, with the result of the receivers finished so far.
func Read(ctx context.Context, in Inspector, receivers []sap.Address, now time.Time) (Result, error) {
	var res Result
	pairs := map[pairKey]*Pair{}
	seen := map[sap.Address]bool{}
	for _, rcv := range receivers {
		if seen[rcv] {
			continue
		}
		seen[rcv] = true
		if err := ctx.Err(); err != nil {
			res.Pairs = sortedPairs(pairs)
			return res, err
		}
		mb, err := readMailbox(ctx, in, rcv, now)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				res.Pairs = sortedPairs(pairs)
				return res, cerr
			}
			res.Unreadable = append(res.Unreadable, Unreadable{Address: rcv, Err: err})
			continue
		}
		res.Foreign += mb.foreign
		res.Unproven += mb.unproven
		res.Capped = res.Capped || mb.capped
		for from, p := range mb.from {
			k := pairKey{from, rcv}
			if q, ok := pairs[k]; ok {
				q.Count += p.Count
				if p.Newest.After(q.Newest) {
					q.Newest = p.Newest
				}
				continue
			}
			pairs[k] = &Pair{From: from, To: rcv, Count: p.Count, Newest: p.Newest}
		}
	}
	res.Pairs = sortedPairs(pairs)
	return res, nil
}

// pairKey identifies a pair while counting.
type pairKey struct{ from, to sap.Address }

// sortedPairs is the pairs in the map, ordered by From, then To.
func sortedPairs(m map[pairKey]*Pair) []Pair {
	out := make([]Pair, 0, len(m))
	for _, p := range m {
		out = append(out, *p)
	}
	slices.SortStableFunc(out, func(a, b Pair) int {
		return cmp.Or(compareAddr(a.From, b.From), compareAddr(a.To, b.To))
	})
	return out
}

func compareAddr(a, b sap.Address) int {
	return cmp.Or(cmp.Compare(a.Owner, b.Owner), cmp.Compare(a.Group, b.Group), cmp.Compare(a.Instance, b.Instance))
}

// mailbox is what one receiver's inbox held in the window.
type mailbox struct {
	from     map[sap.Address]*Pair
	foreign  int
	unproven int
	capped   bool
}

// readMailbox reads one receiver's inbox back to the start of the window. Its counts are returned only on success.
// A page is a range of sequences, so a page may hold fewer messages than asked for, or none when every sequence of it
// was deleted; an empty page does not end the read while older sequences remain.
func readMailbox(ctx context.Context, in Inspector, rcv sap.Address, now time.Time) (*mailbox, error) {
	oldest := now.Add(-Window)
	newest := now.Add(futureSlack)
	mb := &mailbox{from: map[sap.Address]*Pair{}}
	var to uint64 // 0: from the last message
	for page := 0; ; page++ {
		if page == maxPages {
			mb.capped = true
			return mb, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		insp, err := in.InspectInbox(ctx, rcv, admin.InspectOptions{To: to, Limit: pageSize})
		if err != nil {
			return nil, err
		}
		if insp == nil || insp.Stream.Messages == 0 {
			return mb, nil
		}
		if len(insp.Messages) == 0 {
			// Every sequence of the requested range [hi-pageSize+1, hi] is gone: step below it, or stop at the start.
			hi := to
			if hi == 0 {
				hi = insp.Stream.LastSeq
			}
			if hi < insp.Stream.FirstSeq+uint64(pageSize) {
				return mb, nil
			}
			to = hi - uint64(pageSize)
			continue
		}
		for _, m := range insp.Messages {
			if m.StoredAt.Before(oldest) || m.StoredAt.After(newest) {
				continue
			}
			if m.Reason != "" {
				mb.unproven++
				continue
			}
			from, err := parseSender(m.Sender)
			if err != nil || from.Owner != rcv.Owner {
				mb.foreign++
				continue
			}
			p := mb.from[from]
			if p == nil {
				p = &Pair{}
				mb.from[from] = p
			}
			p.Count++
			if m.StoredAt.After(p.Newest) {
				p.Newest = m.StoredAt
			}
		}
		first := insp.Messages[0]
		if first.StoredAt.Before(oldest) || first.Seq <= 1 || first.Seq <= insp.Stream.FirstSeq {
			return mb, nil
		}
		to = first.Seq - 1
	}
}

// parseSender reads the sender InspectInbox names. The inbox read gives the sender's flat directory key
// (owner_group_instance); the dotted form is accepted too. Anything else is an error.
func parseSender(s string) (sap.Address, error) {
	if strings.Contains(s, "_") {
		return sap.AddressFromFlat(s)
	}
	return sap.ParseAddress(s)
}
