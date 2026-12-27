package endpoint

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// What status says beside its one line (ADR 0319). Every part is advice: a read that fails leaves its part out.

// RecentRefused is how far back status counts refused mail: older refusals are not said again for ever.
const RecentRefused = 7 * 24 * time.Hour

// Notes is what there is to say about this endpoint's inbox; a zero part is nothing to say.
type Notes struct {
	// Refused is the refused messages stored within RecentRefused, and Newest when the newest of them was.
	Refused RefusedCounts
	Newest  time.Time
	// Waiting is the number of waiting messages, set only when it is over wake_count or the oldest is over wake_age;
	// Oldest is when that one was stored, zero when it cannot be read.
	Waiting int
	Oldest  time.Time
	// FullPercent is set when the inbox is near its byte cap.
	FullPercent int
	// Lost is a lower bound on the mail the inbox dropped before this endpoint got it, since the inbox was made, and
	// NewLost how much of it is not yet told for 7 days (lost.go).
	Lost, NewLost uint64
}

// StatusNotes reads them.
func (e *Endpoint) StatusNotes(ctx context.Context, now time.Time) (n Notes) {
	s, err := e.inbox(ctx)
	if err != nil {
		return n
	}
	info := s.CachedInfo()
	classes := e.refusedClasses(streamIdentity(info), info.State.FirstSeq, info.State.LastSeq)
	n.Refused, n.Newest = recentRefused(ctx, e.storedTime(s), classes, now.Add(-RecentRefused))
	in, ci, err := inboxState(ctx, s)
	if err != nil {
		return n
	}
	ev := store.Eviction(in)
	if ev.NearFull() {
		n.FullPercent = int(ev.Fill)
	}
	n.Lost = ev.Unread
	n.NewLost = e.untoldLost(streamIdentity(info), ev.Unread)
	// An inbox with no consumer has acknowledged nothing: every message on no refused list counts as waiting. ReadInbox
	// also leaves out forged mail, so this count can be above what it shows (#3239).
	waiting, floor := int(info.State.Msgs)-len(classes), uint64(0)
	if ci != nil {
		waiting, floor = int(ci.NumPending)+ci.NumAckPending, ci.AckFloor.Stream
		for seq := range classes {
			if seq > ci.Delivered.Stream {
				waiting--
			}
		}
	}
	if waiting <= 0 {
		return n
	}
	var oldest time.Time
	for seq := max(floor+1, info.State.FirstSeq); seq <= info.State.LastSeq; seq++ {
		if _, refused := classes[seq]; refused {
			continue
		}
		if raw, err := storedmsg.Get(ctx, e.nc, s, seq, ""); err == nil {
			oldest = raw.Time
		}
		break
	}
	overCount := e.cfg.WakeCount > 0 && waiting > e.cfg.WakeCount
	overAge := e.cfg.WakeAge > 0 && !oldest.IsZero() && now.Sub(oldest) > e.cfg.WakeAge
	if overCount || overAge {
		n.Waiting, n.Oldest = waiting, oldest
	}
	return n
}

// inboxState is the inputs of store.Eviction for s, and what the server shows of its consumer (nil when it has none).
func inboxState(ctx context.Context, s jetstream.Stream) (store.InboxState, *jetstream.ConsumerInfo, error) {
	info := s.CachedInfo()
	in := store.InboxState{FirstSeq: info.State.FirstSeq, LastSeq: info.State.LastSeq, Bytes: info.State.Bytes, MaxBytes: info.Config.MaxBytes}
	c, err := s.Consumer(ctx, store.Consumer)
	if errors.Is(err, jetstream.ErrConsumerNotFound) {
		return in, nil, nil
	}
	if err != nil {
		return in, nil, err
	}
	ci, err := c.Info(ctx)
	if err != nil {
		return in, nil, err
	}
	in.HaveConsumer = ci.Config.DeliverPolicy == jetstream.DeliverAllPolicy
	in.DeliveredStream, in.DeliveredConsumer = ci.Delivered.Stream, ci.Delivered.Consumer
	return in, ci, nil
}

// storedTime reads when the message seq was stored.
type storedTime func(ctx context.Context, seq uint64) (time.Time, error)

func (e *Endpoint) storedTime(s jetstream.Stream) storedTime {
	return func(ctx context.Context, seq uint64) (time.Time, error) {
		raw, err := storedmsg.Get(ctx, e.nc, s, seq, "")
		if err != nil {
			return time.Time{}, err
		}
		return raw.Time, nil
	}
}

// recentRefused counts the refused messages stored at or after since. A read that fails, the context running out among
// them, gives no count: a smaller number would read as exact. The time is that of the newest that can be read, zero when
// none of those counted can.
func recentRefused(ctx context.Context, get storedTime, classes map[uint64]string, since time.Time) (RefusedCounts, time.Time) {
	seqs, newest, err := recentSeqs(ctx, get, classes, since)
	if err != nil {
		return countRefused(nil), time.Time{}
	}
	recent := map[uint64]string{}
	for _, seq := range seqs {
		recent[seq] = classes[seq]
	}
	return countRefused(recent), newest
}

// recentSeqs is the sequences of classes to count as stored at or after since, ascending, and the time of the newest of
// them that can be read. Sequences are in the order of storing, so every one after the last that was stored before since
// is recent, one whose time cannot be read (hidden headers) with them, and a search over them reads only a few messages
// however many were refused. err is a read that failed: then nothing is known.
func recentSeqs(ctx context.Context, get storedTime, classes map[uint64]string, since time.Time) ([]uint64, time.Time, error) {
	seqs := make([]uint64, 0, len(classes))
	for seq := range classes {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	hidden := map[uint64]bool{} // read once: a long run of them is not read again
	// read reads the time of seqs[i]. A message that is gone is dropped from seqs; gone says so, as the indexes after it
	// have then moved.
	var failed error
	read := func(i int) (at time.Time, ok, gone bool) {
		if hidden[seqs[i]] {
			return at, false, false
		}
		at, err := get(ctx, seqs[i])
		switch {
		case err == nil:
			return at, true, false
		case errors.Is(err, storedmsg.ErrHidden):
			hidden[seqs[i]] = true
		case errors.Is(err, jetstream.ErrMsgNotFound):
			seqs = slices.Delete(seqs, i, i+1)
			return at, false, true
		default:
			failed = err
		}
		return at, false, false
	}
	lo, hi := 0, len(seqs) // the first to count is in [lo, hi]
search:
	for lo < hi {
		mid := (lo + hi) / 2
		// the nearest at or below mid that can be read, else the nearest above it
		for k := range hi - lo {
			i := mid - k
			if i < lo {
				i = lo + k
			}
			at, ok, gone := read(i)
			switch {
			case failed != nil:
				return nil, time.Time{}, failed
			case gone:
				hi--
				continue search
			case ok && at.Before(since):
				lo = i + 1
				continue search
			case ok:
				hi = i
				continue search
			}
		}
		break // none in [lo, hi) can be read: all from lo count
	}
	var newest time.Time
	for i := len(seqs) - 1; i >= lo && newest.IsZero(); i-- {
		at, ok, _ := read(i)
		if failed != nil {
			return nil, time.Time{}, failed
		}
		if ok {
			newest = at
		}
	}
	return seqs[lo:], newest, nil
}
