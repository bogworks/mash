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

// refusedTimeTries bounds the reads of refused messages whose time cannot be read.
const refusedTimeTries = 32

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
	n.Refused, n.Newest = e.recentRefused(ctx, s, classes, now.Add(-RecentRefused))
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
	if ci == nil {
		return n
	}
	waiting := int(ci.NumPending) + ci.NumAckPending
	for seq := range classes {
		if seq > ci.Delivered.Stream {
			waiting--
		}
	}
	if waiting <= 0 {
		return n
	}
	var oldest time.Time
	for seq := max(ci.AckFloor.Stream+1, info.State.FirstSeq); seq <= info.State.LastSeq; seq++ {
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

// recentRefused counts the refused messages stored at or after since. Sequences are in the order of storing, so a
// search over them reads only a few messages however many were refused.
func (e *Endpoint) recentRefused(ctx context.Context, s jetstream.Stream, classes map[uint64]string, since time.Time) (RefusedCounts, time.Time) {
	seqs := make([]uint64, 0, len(classes))
	for seq := range classes {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	tries := 0
	// drop the newest while its time cannot be read: newest is the time of the last that can.
	var newest time.Time
	for len(seqs) > 0 && newest.IsZero() && tries < refusedTimeTries {
		if raw, err := storedmsg.Get(ctx, e.nc, s, seqs[len(seqs)-1], ""); err == nil {
			newest = raw.Time
		} else {
			seqs = seqs[:len(seqs)-1]
		}
		tries++
	}
	if newest.IsZero() || newest.Before(since) {
		return countRefused(nil), time.Time{}
	}
	lo, hi := 0, len(seqs)-1 // seqs[hi] is recent
	for lo < hi && tries < 2*refusedTimeTries {
		mid := (lo + hi) / 2
		raw, err := storedmsg.Get(ctx, e.nc, s, seqs[mid], "")
		tries++
		switch {
		case err != nil: // a time that cannot be read is not counted as recent
			seqs = slices.Delete(seqs, mid, mid+1)
			hi--
		case raw.Time.Before(since):
			lo = mid + 1
		default:
			hi = mid
		}
	}
	recent := map[uint64]string{}
	for _, seq := range seqs[hi:] {
		recent[seq] = classes[seq]
	}
	return countRefused(recent), newest
}
