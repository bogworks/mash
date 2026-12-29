package delivery

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	cmdrender "github.com/bogworks/mash/internal/cmdcore/render"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/spool"
	"github.com/bogworks/mash/internal/store"
)

// Hook delivery (mash v0.2.0). Once a Claude Code hook (`mash hook`) has run in this session, mail goes to the spool instead
// of the channel. A message is held unacked while spooled and acked once a hook has shown it, so the inbox consumer's
// unread count keeps meaning "not yet seen". A hook runs after every tool call and with every prompt, so a busy session
// sees its mail with no turn of its own; only mail left unshown for the idle wake (45 s by default) wakes the session,
// with one channel event that is the summary line alone (its UserPromptSubmit hook then shows the mail). Only mail
// whose kind wakes (blocker, question, task; or urgent), or a result that answers one of those this endpoint sent
// (asked.go, ADR 0294), counts for that: other result and fyi mail waits for the next hook run and never wakes the session, but is covered by the summary when a waking message is held; unless a backlog of it
// reaches half the consumer's limit (SpoolWakeCount) or a quarter of the inbox's byte limit (SpoolWakeBytes), when it wakes the session to drain. A wake that lands no
// turn is repeated while a waking message is still held, with backoff (2x the idle wake after the first wake, then 4x,
// doubling, to 30 minutes); a drain resets it, and with no hook run in the session at all it stops after HooklessWakes
// wakes (delivery/hookless.go, ADR 0041). Before any hook has run, delivery is the channel's, as before, and
// nothing is spooled, so no message is ever shown twice across the switch-over. A session marked SpoolFromStart
// is hooked from the start: mail is spooled from the first message and acked only once a hook has drained it, never on a
// channel write; a wake is a hint, not a receipt. Claude opts in (MASH_SPOOL_FROM_START) because it drops channel events
// that arrive before its first user message, so an early channel ack loses the mail. A host that also takes no channel
// delivery at all (NoChannel: Pi), or whose operator set MASH_SPOOL_REQUIRED (spoolrequired.go), never falls back to the channel: mail the spool cannot take is held unacked.

var (
	// SpoolCheck is how often serve looks for messages the hook has drained.
	SpoolCheck = 250 * time.Millisecond
	// SpoolKeepAlive is how often a held message's ack deadline (the consumer's 30 s AckWait) is pushed back.
	SpoolKeepAlive = 10 * time.Second
	// SpoolMaxBytes bounds the held bodies. Past it, new mail is not spooled but left in NATS (nak with a delay),
	// where the unread count shows it: never dropped. The consumer's MaxAckPending bounds the count.
	SpoolMaxBytes = 32 << 20
	// SpoolWakeCount is the held count at which mail that never wakes (result, fyi) wakes the session anyway, to drain
	// before the backlog fills the consumer's MaxAckPending (1000, internal/store) and waking mail behind it cannot be
	// delivered: half of it.
	SpoolWakeCount = 500
	// SpoolWakeBytes does the same for held bodies, well below the inbox stream's InboxMaxBytes (16 MiB, headers
	// included), past which NATS discards the oldest messages, unacked ones too (codex H1 on #75): a quarter of it.
	SpoolWakeBytes = store.InboxMaxBytes / 4
	// SpoolWakeHardCount is the held count, as a multiple of SpoolWakeCount (3/2: 750 at the default), past which the
	// drain no longer holds back a crowded wake. Growth detection after a drain is best effort (arrivals can land in
	// the same pass as the drain), so this line does not depend on it: it stays well under the consumer's 1,000
	// pending-message limit (ADR 0069).
	spoolWakeHardNum, spoolWakeHardDen = 3, 2
	// IdleWake is how long spooled mail waits for a hook before serve wakes the session: an idle session runs none. It is
	// the default when Config.IdleWake is unset (production sets it: MASH_IDLE_WAKE / "idle_wake"), and the tests' knob.
	IdleWake       = 45 * time.Second
	SpoolFullDelay = 30 * time.Second
)

func (d Holding) Hooked() bool {
	return d.Spool != nil && (d.FromStart || d.Spool.HookedSince(d.Since))
}

// hold leaves a batch unacked in the inbox, redelivered after spoolFullDelay: the delivery of a no-channel endpoint that
// has no spool, or whose spool will not take a message.
func hold(batch []Pending) {
	for _, p := range batch {
		_ = p.Msg.NakWithDelay(SpoolFullDelay)
	}
}

// Held is what the spool holds unacked, by (stream, sequence).
type Held struct {
	Ctx        context.Context // what the spool lock waits follow: ends with serve (nil: never, as in a test)
	Msgs       map[spool.Ref]Pending
	At         map[spool.Ref]time.Time // when each was spooled
	Bytes      int
	Stored     int                // the held messages' stored size, headers included, as the inbox stream counts it
	alive      time.Time          // the last keep-alive
	WakeAt     time.Time          // when the session was last woken; zero once a hook has drained since
	Wakes      int                // wakes since a hook last drained: the backoff exponent
	HookSeen   time.Time          // hookAt on the backlog clock (tests move it)
	hookAt     time.Time          // when a hook last drained: the idle spell is measured from here, and a crowded backlog stops waking at once
	hookHeld   int                // the held count right after the last drain: a backlog above it has grown since
	hookStored int                // the held stored size right after the last drain
	added      int                // messages spooled since the last settle: arrivals of the current pass, not yet seen by a drain check
	Listed     map[spool.Ref]bool // messages a hook listed in a digest and the model has not read: announced, so they never wake (ADR 0046)
	Rung       map[spool.Ref]bool // urgent messages a wake has already announced
	Fails      map[spool.Ref]int  // consecutive spool failures per message
	Failed     bool               // a spool failure is logged for the current spell
	full       bool               // the byte cap turned a message away since a hook last drained
	Seen       seenMarks          // the deliver loop's seen set: a dropped message is forgotten there, so its redelivery is shown
}

// NewHeld is an empty Held for a deliver loop: its spool lock waits follow ctx, and a dropped message is forgotten in
// seen.
func NewHeld(ctx context.Context, seen seenMarks) *Held {
	return &Held{Ctx: ctx, Msgs: map[spool.Ref]Pending{}, At: map[spool.Ref]time.Time{}, Rung: map[spool.Ref]bool{}, Fails: map[spool.Ref]int{}, Seen: seen}
}

// Redelivered reports whether p is another delivery of a message held. If it is, the held message takes p's handle and
// wire size, so the eventual ack and keep-alives use the newest delivery.
func (h *Held) Redelivered(p Pending) bool {
	hp, ok := h.Msgs[refOf(p.Mail)]
	if !ok {
		return false
	}
	hp.Msg, hp.Wire = p.Msg, p.Wire
	h.Msgs[refOf(p.Mail)] = hp
	return true
}

// SpoolTries is how many times a message is spooled before the channel delivers it instead.
const SpoolTries = 3

// HoldsWithoutSpool leaves batch in the inbox, unacked, and reports true when there is no spool and no channel.
func (d Holding) HoldsWithoutSpool(batch []Pending) bool {
	if !d.noChannel || d.Spool != nil {
		return false
	}
	hold(batch)
	return true
}

// AckShownBefore acks the messages of show that a hook has drained and returns the others. A tombstone that survived a
// restart marks mail a hook already showed: ack it, never show it again, even before a hook has run in this session
// (codex H1 on #21, round 5).
func (d Holding) AckShownBefore(show []Pending) []Pending {
	if d.Spool == nil {
		return show
	}
	kept := show[:0]
	for _, p := range show {
		if d.Spool.IsDrained(refOf(p.Mail)) {
			d.Ack(p)
		} else {
			kept = append(kept, p)
		}
	}
	return kept
}

// SpoolBatch spools show for the next hook run. A message a hook already showed (a redelivery after a restart) is
// acked, not spooled again. It returns the messages the spool would not take that are the channel's to deliver.
func (d Holding) SpoolBatch(show []Pending, h *Held, seen seenMarks) []Pending {
	var fallback []Pending // messages the spool would not take: the channel's, as before any hook
	for _, p := range show {
		seq := refOf(p.Mail)
		switch {
		case d.Spool.IsDrained(seq):
			d.ackDrained(p)
		case h.Msgs[seq].Msg != nil: // already held: the consumer redelivered it; keep the newest handle (codex H1 on #21)
			hp := h.Msgs[seq]
			hp.Msg, hp.Wire = p.Msg, p.Wire
			h.Msgs[seq] = hp
			continue
		case h.Bytes+len(p.Mail.Body) > SpoolMaxBytes:
			h.full = true
			_ = p.Msg.NakWithDelay(SpoolFullDelay)
			continue
		default:
			wrote, err := d.PutEntry(p)
			if !wrote {
				// The lease is not held now: nothing is written, nothing is seen or acked. Nak'd as dropUnleased does,
				// so the new holder is redelivered it at once.
				_ = p.Msg.NakWithDelay(time.Second) // a second, not at once: an unconfirmed lease would otherwise redeliver in a loop
				d.Core.Waking().Done(seq)
				continue
			}
			if err != nil {
				d.NoteSpoolFault(err)
				if !h.Failed && !d.FaultOn {
					h.Failed = true
					d.Core.Logger().Printf("spool #%s: %v (retried, then delivered by the channel)", FormatMsgRef(seq), err)
				}
				if h.Fails[seq]++; h.Fails[seq] >= SpoolTries {
					delete(h.Fails, seq)
					fallback = append(fallback, p)
				} else {
					_ = p.Msg.NakWithDelay(500 * time.Millisecond)
				}
				continue
			}
			h.Failed = false
			if d.FaultOn {
				d.Fault.Clear()
			}
			delete(h.Fails, seq)
			h.Msgs[seq] = p
			h.added++
			h.At[seq] = time.Now()
			h.Bytes += len(p.Mail.Body)
			h.Stored += storedSize(p)
			d.Core.RecordDelivered(p) // spooled: record before anything acks it
		}
		seen.Mark(p)
	}
	if len(fallback) > 0 && (d.noChannel || (d.FromStart && !d.Spool.HookedSince(d.Since)) || d.Hl.State(time.Time{}) != HooklessNone) {
		// The channel would ack what no hook has shown; before a hook, Claude drops channel events too. And when the
		// last HooklessWakes wakes started no turn, a wake is not landing, so a channel write is not proof of delivery
		// (issue #40): hold it, unacked, until a hook or the read tool shows it.
		hold(fallback)
		return nil
	}
	return fallback
}

// PutEntry writes p's entry to the spool. held is false when nothing was written because the lease is not held. Delivery
// is at least once: a duplicate is accepted, a lost message never.
func (d Holding) PutEntry(p Pending) (held bool, err error) {
	if !d.Core.HoldsLease() { // the own lease is gone (flag only): nothing is written
		return false, nil
	}
	return true, d.Spool.Put(EntryOf(p.Mail))
}

// TestSettleSeam is a test seam: called in settleHeld after the per-entry loop, before the drain is acted on. Nil in
// production.
var TestSettleSeam func()

// SettleHeld acks what a hook has drained, keeps the rest from being redelivered, and wakes an idle session.
func (d Holding) SettleHeld(deliver Deliverer, h *Held) {
	defer func() { h.added = 0 }()
	d.DropHeld(h)
	d.HeldN.Store(int32(len(h.Msgs)))
	if d.Spool == nil {
		return
	}
	hl := d.Hl.State(time.Time{}) // also ends a spell when a hook has run, even with nothing held
	if len(h.Msgs) == 0 {
		return
	}
	ran := false
	for seq, p := range h.Msgs {
		if !h.Listed[seq] && d.Spool.IsListed(seq) {
			// Listed in a digest: the model was told of it, so it neither rings nor wakes again and is not a waking
			// message for orchestrators, but it stays unacked until read (ADR 0046). The hook ran: the idle spell restarts.
			if h.Listed == nil {
				h.Listed = map[spool.Ref]bool{}
			}
			h.Listed[seq] = true
			d.Core.Waking().Listed(seq)
			h.WakeAt, h.Wakes = time.Time{}, 0
			h.HookSeen = BacklogClock() // a digest is a hook run: the session is busy, as after a drain
		}
		if d.Spool.IsDrained(seq) {
			ran = true
			d.ackDrained(p)
			h.Bytes -= len(p.Mail.Body)
			h.Stored -= storedSize(p)
			delete(h.Msgs, seq)
			delete(h.At, seq)
			delete(h.Rung, seq)
			delete(h.Listed, seq)
			h.full = false
			h.WakeAt, h.Wakes = time.Time{}, 0 // a hook ran: the session is not idle, and the next idle spell may wake it again
			h.hookAt = time.Now()
			h.HookSeen = BacklogClock()
		}
	}
	d.HeldN.Store(int32(len(h.Msgs)))
	if TestSettleSeam != nil {
		TestSettleSeam()
	}
	if ran {
		// A drain shows a bounded batch: an urgent message it left held was not shown, so it may ring again
		// (codex H1 on #23). Judged live: an entry
		// the hook drained after the loop above read it was shown.
		for seq, p := range h.Msgs {
			if p.Mail.Urgent && !d.Spool.IsDrained(seq) {
				delete(h.Rung, seq)
			}
		}
		// The count before this pass's arrivals: mail that landed in the same pass as the drain counts as growth.
		h.hookHeld, h.hookStored = max(len(h.Msgs)-h.added, 0), h.Stored
	}
	d.HealHeld(h)
	if !d.wakeIfIdle(deliver, h, hl) {
		d.WakeBacklog(deliver, h, hl)
	}
	if time.Since(h.alive) >= SpoolKeepAlive {
		for _, p := range h.Msgs {
			_ = p.Msg.InProgress()
		}
		h.alive = time.Now()
	}
}

// wakeIfIdle sends the summary line of the held mail once some of it has waited the idle wake for a hook, and again while
// it is still held and no hook has drained: wakeBackoff after the previous wake, doubling each time. A drain resets
// it. Only mail that wakes (Endpoint.wakes) counts, and the summary covers all held mail. Urgent mail wakes at once, any
// kind, each urgent message once. A backlog near capacity (SpoolWakeCount held, SpoolWakeBytes held, or the byte cap
// having turned mail away) counts as waking and wakes at once, without the idle wait, so it is drained before waking
// mail behind it cannot be delivered; later wakes keep the backoff. Under SpoolFromStart, until the first hook has run
// in this serve, mail that wakes (Endpoint.wakes) rings at once like urgent mail, each message once, with no idle wait: a fresh session has run no hook to drain it, and
// waiting out the idle wake would delay its first mail. That ring does not start the backoff, so the idle wake still
// follows if it starts no turn (Claude Code may drop a channel event before its first prompt). Other result and fyi mail still waits. Once a hook has run, the rules above apply unchanged.
func (d Holding) wakeIfIdle(deliver Deliverer, h *Held, hl Hookless) bool {
	if len(h.Msgs) == 0 {
		return false
	}
	var ring []spool.Ref
	// Listed mail was announced by the digest and waits for the model to read it: it never wakes (ADR 0046).
	if len(h.Msgs) == len(h.Listed) {
		return false
	}
	// Before the first hook, waking mail rings at once (see above).
	prehook := d.FromStart && !d.Spool.HookedSince(d.Since)
	oldest := time.Time{} // the longest-held waking message
	crowded := len(h.Msgs) >= SpoolWakeCount || h.Stored >= SpoolWakeBytes || h.full
	for seq, p := range h.Msgs {
		if h.Listed[seq] {
			continue
		}
		// Counted as waking stays so while held: the note that made it so may be cleaned away meanwhile.
		wakes := d.Core.Waking().Counted(seq) || d.Core.Wakes(p.Mail)
		if wakes {
			d.Core.Waking().Promote(seq) // a result whose note was not there yet when it arrived
		}
		if (p.Mail.Urgent || (prehook && wakes)) && !h.Rung[seq] && !d.Spool.IsDrained(seq) {
			ring = append(ring, seq)
		}
		if t := h.At[seq]; (crowded || p.Mail.Urgent || wakes) && (oldest.IsZero() || t.Before(oldest)) {
			oldest = t
		}
	}
	// The one notice of the proven state goes out for held mail of any kind: with no hook to drain it, result and fyi mail
	// would stay unread unless the model checks.
	notice := hl == HooklessProven && !d.Hl.Noticed()
	if oldest.IsZero() && !notice {
		return false // only fyi mail and results nobody here asked for: it waits for the next hook run
	}
	// due: the normal idle/backoff rule says wake now. urgent: an urgent message rings. A wake that is neither is a
	// pre-hook ring alone, and it must not start the backoff.
	var due, atOnce bool
	if !h.WakeAt.IsZero() {
		due = !oldest.IsZero() && BacklogClock().Sub(h.WakeAt) >= WakeBackoff(d.IdleWake(), h.Wakes)
	} else {
		// A crowded backlog wakes at once: waiting could cost mail behind it (codex H2 on #75). Not while a hook is
		// draining it: a drain shows a bounded batch, the held count stays high for many runs, and the idle spell
		// restarts at each (ADR-0028: a busy session is never woken).
		since := oldest
		if h.hookAt.After(since) {
			since = h.hookAt
		}
		// The drain suppresses the wake only while it makes headroom: the backlog has not grown since it, the stream
		// is not full, and the held bytes and count are under hard lines (half the inbox limit, 3/2 of SpoolWakeCount)
		// past which a crowded backlog always wakes at once (ADR 0069).
		active := !h.hookAt.IsZero() && time.Since(h.hookAt) < d.IdleWake() && !h.full &&
			len(h.Msgs) <= h.hookHeld && h.Stored <= h.hookStored && h.Stored < SpoolWakeBytes*2 &&
			len(h.Msgs) < SpoolWakeCount*spoolWakeHardNum/spoolWakeHardDen
		// The stream's own headroom is read only when everything else already holds (a crowded backlog just after a
		// drain), and an unreadable stream counts as full.
		if active && crowded && !d.StreamHasHeadroom(context.Background()) {
			active = false
		}
		atOnce = crowded && !active
		due = !oldest.IsZero() && (atOnce || time.Since(since) >= d.IdleWake())
	}
	urgent := false
	for _, seq := range ring {
		if h.Msgs[seq].Mail.Urgent {
			urgent = true
			break
		}
	}
	// No hook is running in this session (delivery/hookless.go): re-waking cannot get the mail shown, so nothing repeats. A new
	// waking message still rings once (above), and the entry into the proven state sends one wake that says how to
	// read the mail.
	if hl != HooklessNone {
		due = false
	}
	// One last-wake time for every kind of wake: an idle wake is spaced from the last wake of any kind (a backlog wake
	// included) by the idle backoff. A ring (urgent mail, or the first mail of a fresh session) is exempt from the
	// reading, so urgent mail still wakes an idle session at once; it still sets the time below.
	// A backlog near capacity wakes at once for the same reason (above).
	if len(ring) == 0 && !atOnce && !d.LastWake.IsZero() && BacklogClock().Sub(d.LastWake) < WakeBackoff(d.IdleWake(), h.Wakes) {
		due = false
	}
	if len(ring) == 0 && !due && !notice {
		return false
	}
	seqs := make([]spool.Ref, 0, len(h.Msgs))
	for seq := range h.Msgs {
		if !h.Listed[seq] { // the summary does not announce listed mail again
			seqs = append(seqs, seq)
		}
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i].Less(seqs[j]) })
	mails := make([]render.Mail, len(seqs))
	ids := make([]string, len(seqs))
	for i, seq := range seqs {
		mails[i] = h.Msgs[seq].Mail
		ids[i] = FormatMsgRef(seq)
	}
	cfg := d.Core.Config()
	line, _, _ := strings.Cut(render.Batch(cfg.Name, cfg.Owner, mails, cfg.BatchMsgs, cfg.BatchBytes), "\n")
	if hl == HooklessProven {
		line += " " + HooklessReadHint
	}
	meta := map[string]string{"to": cfg.Name, "count": strconv.Itoa(len(mails)), "seqs": strings.Join(ids, ","), "wake": "true"}
	if err := deliver(line, meta); err != nil {
		d.Core.Logger().Printf("wake failed, retried next check: %v", err)
		return false
	}
	d.Hl.Woke(hl == HooklessProven)
	d.LastWake = BacklogClock()
	if due || urgent {
		h.WakeAt = BacklogClock()
		h.Wakes++
	}
	for _, seq := range ring {
		h.Rung[seq] = true
	}
	return true
}

// WakeCooldown is the least time between two backlog wakes of an endpoint, and how long after serve starts the first
// waits: 10 minutes (the specification's "at most once every 10 minutes and not in the first 10 minutes").
const WakeCooldown = 10 * time.Minute

// WakeRecount is how long a count of the inbox that found no backlog stands before the wake reads it again.
const WakeRecount = time.Minute

// wakeNoMax bounds a cached no for an unchanged held set. Mail past the consumer's pending limit stays in the stream
// and changes neither the held set nor its signature, so a no that never expired could hide a backlog (ADR 0151). An
// inbox that grows past what serve holds is recounted at least this often: a tenth of the reads once a minute.
const wakeNoMax = 10 * time.Minute

// BacklogClock is the clock of the backlog wake and the age of the mail it judges; tests replace it.
var BacklogClock = time.Now

// arrived is when a held message reached the inbox: the stream's time on the message, else when it was spooled.
func (h *Held) arrived(seq spool.Ref, p Pending) time.Time {
	if !p.Mail.At.IsZero() {
		return p.Mail.At
	}
	return h.At[seq]
}

// WakeBacklog wakes the session when the mail waiting for it is a backlog, whatever the kinds of the messages: more
// than cfg.WakeCount messages are waiting (0 turns it off), or the oldest has waited longer than cfg.WakeAge (0 turns it
// off). Waiting means held and not yet acknowledged: mail a hook showed in full or the model read is gone from the
// count, mail only listed in a digest is still waiting and counts. The wake is the summary line of all waiting mail
// (listed included, so the line says how many wait), at most once every wakeCooldown from the previous backlog wake and
// not until wakeCooldown after serve started: a restart keeps nothing, so a backlog already over at start wakes once at
// 10 minutes. A drain does not reset the cooldown. The cooldown runs from the last wake of any kind (idle, urgent or
// backlog: one time, lastWake), so a backlog wake never follows another wake within it, and it is not sent while a
// hook has run within it (the session is busy) or when no hook is known to run in the session (suspected or proven hookless).
func (d Holding) WakeBacklog(deliver Deliverer, h *Held, hl Hookless) {
	cfg := d.Core.Config()
	if cfg.WakeCount <= 0 && cfg.WakeAge <= 0 {
		return
	}
	// No hook is running in this session (delivery/hookless.go): a repeated wake cannot get the mail shown, as for the idle wake.
	if hl != HooklessNone {
		return
	}
	now := BacklogClock()
	if d.WakeStart.IsZero() || now.Sub(d.WakeStart) < WakeCooldown ||
		(!d.LastWake.IsZero() && now.Sub(d.LastWake) < WakeCooldown) {
		return
	}
	// A hook ran within the spacing window: the session is busy, and a busy session is never woken (ADR 0028).
	if !h.HookSeen.IsZero() && now.Sub(h.HookSeen) < WakeCooldown {
		return
	}
	// Any hook run counts, not only one that listed or drained something new: the spool's marker is the last run.
	if t, ok := d.Spool.LastHook(); ok {
		if ago := now.Sub(t); ago >= 0 && ago < WakeCooldown {
			return
		}
	}
	// A count that said no is not asked again for wakeRecount: the check runs every tick.
	if !d.WakeNoAt.IsZero() && now.Sub(d.WakeNoAt) < WakeRecount {
		return
	}
	seqs := make([]spool.Ref, 0, len(h.Msgs))
	for seq := range h.Msgs {
		if !d.Spool.IsDrained(seq) {
			seqs = append(seqs, seq)
		}
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i].Less(seqs[j]) })
	// A no that rests on the inbox count stands while the held set is the one it was given for (same count, same highest
	// sequence: arrivals raise the highest, acknowledged mail lowers the count) and, when WakeAge is on, until the oldest
	// waiting message could pass it. Held mail from senders no longer verified keeps the set over the limits while the
	// count says no, and must not make a full inbox read every wakeRecount.
	sig := heldSig{n: len(seqs)}
	if len(seqs) > 0 {
		sig.top = seqs[len(seqs)-1]
	}
	if d.wakeNo.set && d.wakeNo.sig == sig && now.Before(d.wakeNo.until) {
		return
	}
	// held is the held set less the sequences the inbox count leaves out (own stream only), and its oldest arrival.
	held := func(dropped map[uint64]bool) ([]spool.Ref, time.Time) {
		kept := make([]spool.Ref, 0, len(seqs))
		oldest := time.Time{}
		for _, seq := range seqs {
			if seq.Stream == "" && dropped[seq.Seq] {
				continue
			}
			kept = append(kept, seq)
			if t := h.arrived(seq, h.Msgs[seq]); oldest.IsZero() || t.Before(oldest) {
				oldest = t
			}
		}
		return kept, oldest
	}
	overOf := func(n int, oldest time.Time) bool {
		if cfg.WakeCount > 0 && n > cfg.WakeCount {
			return true
		}
		return cfg.WakeAge > 0 && n > 0 && !oldest.IsZero() && now.Sub(oldest) > cfg.WakeAge
	}
	kept, oldest := held(nil)
	if !overOf(len(kept), oldest) {
		return
	}
	// The held set says it may be a backlog; the decision is made on the inbox's own count (what `mash inbox` shows:
	// one bounded pass over the waiting messages, leaving out mail the list leaves out). Mail whose sender is no longer
	// verifiable, held from before, does not wake the session for mail it will not show. The read runs in the
	// background (wakeReading): while no reading is fresh this tick is skipped, never blocked. Without a connection
	// the held set stands.
	var dropped map[uint64]bool
	counted := false
	if d.Core.HasInbox() {
		rd, ok, fresh := d.wakeReading(now)
		if !fresh {
			return
		}
		dropped = rd.Dropped // the scanned part's, also when the count itself is not usable
		if ok {
			counted = true
			if !overOf(rd.Waiting, rd.Oldest) {
				d.WakeNoAt = now
				d.wakeNo = d.noteNo(sig, rd.Waiting, rd.Oldest, now)
				return
			}
		}
	}
	seqs, oldest = held(dropped)
	if len(seqs) == 0 {
		// Every held message is from a dropped sender: nothing to show. Not counted again until the held set changes or wakeNoMax passes.
		d.WakeNoAt = now
		d.wakeNo = wakeNo{set: true, sig: sig, until: now.Add(wakeNoMax)}
		return
	}
	if !counted {
		// No usable count: the held set decides, less the dropped senders (#1054).
		if !overOf(len(seqs), oldest) {
			d.WakeNoAt = now
			return
		}
	}
	mails := make([]render.Mail, len(seqs))
	ids := make([]string, len(seqs))
	listed := 0
	for i, seq := range seqs {
		mails[i] = h.Msgs[seq].Mail
		ids[i] = FormatMsgRef(seq)
		if h.Listed[seq] {
			listed++
		}
	}
	line, _, _ := strings.Cut(render.Batch(cfg.Name, cfg.Owner, mails, cfg.BatchMsgs, cfg.BatchBytes), "\n")
	line += " waiting, the oldest for " + cmdrender.Age(now.Sub(oldest)) + "."
	if listed > 0 {
		line += " " + strconv.Itoa(listed) + " already listed: read them with the read tool (#seq)."
	}
	meta := map[string]string{"to": cfg.Name, "count": strconv.Itoa(len(mails)), "seqs": strings.Join(ids, ","), "wake": "true"}
	if err := deliver(line, meta); err != nil {
		// Retried after wakeRecount, not on the next tick (the next check after the recount interval): a failing deliver is
		// not repeated every 250 ms.
		d.WakeNoAt = now
		d.Core.Logger().Printf("wake failed, retried next check: %v", err)
		return
	}
	d.Hl.Woke(false)
	d.LastWake = now
	// The backlog wake starts the idle backoff like any other wake, so an idle wake does not follow it within seconds.
	h.WakeAt = now
	h.Wakes++
}

// heldSig names a held set: how many messages wait in it and the highest sequence among them.
type heldSig struct {
	n   int
	top spool.Ref
}

// wakeNo is a no the inbox count gave the backlog wake: for the held set sig, until the time (zero: while the set
// stands, but never past wakeNoMax from the reading).
type wakeNo struct {
	set   bool
	sig   heldSig
	until time.Time
}

// noteNo is the no the count (waiting messages, the oldest read) gave for the held set sig. The count part of the answer
// cannot change without the held set changing; the age part flips when the oldest waiting message passes WakeAge, so
// the no stands until then and the next tick after it reads again.
func (d Holding) noteNo(sig heldSig, waiting int, oldest, now time.Time) wakeNo {
	n := wakeNo{set: true, sig: sig, until: now.Add(wakeNoMax)}
	cfg := d.Core.Config()
	if cfg.WakeAge > 0 && waiting > 0 && !oldest.IsZero() {
		if u := oldest.Add(cfg.WakeAge); u.Before(n.until) {
			n.until = u
		}
	}
	return n
}

// WaitingReading is the inbox's count for the backlog wake.
type WaitingReading struct {
	Waiting int             // messages waiting, as `mash inbox` counts them (an upper bound when the read was partial)
	Oldest  time.Time       // the oldest waiting message read
	Dropped map[uint64]bool // sequences the count leaves out
}

// wakeResult is the last reading of the inbox for the backlog wake.
type wakeResult struct {
	rd WaitingReading
	ok bool      // the count is usable (see waitingNow)
	at time.Time // when the read started, on the backlog clock
}

// wakeReading is the cached reading of the inbox when one was read within wakeRecount (fresh). Otherwise it starts one
// read in the background, at most one at a time, and reports not fresh: the caller skips this tick and the next one
// uses the result. It never blocks on the read.
func (d Holding) wakeReading(now time.Time) (rd WaitingReading, ok, fresh bool) {
	d.WakeMu.Lock()
	defer d.WakeMu.Unlock()
	if c := d.wakeCached; !c.at.IsZero() && now.Sub(c.at) >= 0 && now.Sub(c.at) < WakeRecount {
		return c.rd, c.ok, true
	}
	if !d.WakeInFlight {
		d.WakeInFlight = true
		go func() {
			read := d.WakeRead
			if read == nil {
				read = d.WaitingNow
			}
			rd, ok := read(now)
			d.WakeMu.Lock()
			d.wakeCached = wakeResult{rd: rd, ok: ok, at: now}
			d.WakeInFlight = false
			d.WakeMu.Unlock()
		}()
	}
	return WaitingReading{}, false, false
}

// wakeContext is the context of the wake's background reads: cancelled by Close, so an in-flight read ends with the
// endpoint.
func (d *DeliveryState) wakeContext() context.Context {
	d.WakeMu.Lock()
	defer d.WakeMu.Unlock()
	if d.wakeCtx == nil {
		d.wakeCtx, d.wakeCancel = context.WithCancel(context.Background())
	}
	return d.wakeCtx
}

// StopWake cancels the wake's reads; later ones start cancelled.
func (d *DeliveryState) StopWake() {
	d.wakeContext()
	d.WakeMu.Lock()
	d.wakeCancel()
	d.WakeMu.Unlock()
}

// WakeReadTimeout bounds the wake's read of the inbox; the settle loop waits on it.
var WakeReadTimeout = 5 * time.Second // a var so tests on a loaded runner can raise it

// WaitingNow is the inbox's count of waiting messages and the time of the oldest, the same count `mash inbox` reports
// (readInbox, new messages only: one pass over the waiting backlog, bounded by the same cap). ok is false when the
// count cannot be used: not read, or only partly read (the cap, an error, the timeout) with what was read not yet over
// the wake's count or age. When what was read is already over, the decision is made on it.
func (d Holding) WaitingNow(now time.Time) (rd WaitingReading, ok bool) {
	if !d.Core.HasInbox() {
		return WaitingReading{}, false
	}
	ctx, cancel := context.WithTimeout(d.wakeContext(), WakeReadTimeout)
	defer cancel()
	r, err := d.Core.ReadWaiting(ctx)
	if err != nil && !r.Partial {
		d.Core.Logger().Printf("wake: inbox count not read, using the held mail: %v", err)
		return WaitingReading{}, false
	}
	rd = WaitingReading{Waiting: r.Waiting, Oldest: r.Oldest, Dropped: r.Dropped}
	cfg := d.Core.Config()
	if !r.Partial {
		return rd, true
	}
	over := cfg.WakeCount > 0 && r.ShownWaiting > cfg.WakeCount
	if !over && cfg.WakeAge > 0 && r.ShownWaiting > 0 && !r.Oldest.IsZero() {
		over = now.Sub(r.Oldest) > cfg.WakeAge
	}
	if !over {
		d.Core.Logger().Printf("wake: inbox count only partly read (err %v), using the held mail", err)
	}
	return rd, over
}

// headroomTTL is how long a stream-info reading stands; headroomTimeout bounds one read.
const (
	headroomTTL     = 5 * time.Second
	headroomTimeout = 2 * time.Second
)

// StreamHasHeadroom reports whether the inbox stream holds under half its byte limit, retained history included
// (ADR 0069). The reading is cached for headroomTTL; any error or timeout counts as no headroom.
func (d Holding) StreamHasHeadroom(ctx context.Context) bool {
	d.headMu.Lock()
	defer d.headMu.Unlock()
	if !d.headAt.IsZero() && time.Since(d.headAt) < headroomTTL {
		return d.headOK
	}
	ctx, cancel := context.WithTimeout(ctx, headroomTimeout)
	defer cancel()
	b, m, err := d.Core.StreamBytes(ctx)
	d.headOK = err == nil && m > 0 && b < m/2
	d.headAt = time.Now()
	return d.headOK
}

// ackDrained acks a message a hook has shown. ClientOptions.BeforeAck is called first.
func (d Holding) ackDrained(p Pending) {
	d.Core.BeforeAck(p.Mail.Seq)
	d.Ack(p)
}

// Ack acks a shown message and forgets it in the spool, but only once the server has confirmed the ack: a lost
// fire-and-forget ack would leave the message unacked with no tombstone, to be shown again.
func (d Holding) Ack(p Pending) {
	defer d.Core.Waking().Done(refOf(p.Mail)) // shown, whether or not the server confirms the ack
	if !d.Core.MayAck(false) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.Core.AckTimeout())
	defer cancel()
	if err := p.Msg.DoubleAck(ctx); err != nil {
		d.Core.Logger().Printf("ack #%s: %v", p.Mail.Num(), err)
		return // the tombstone stays: a redelivery is acked then
	}
	if err := d.Spool.Acked(refOf(p.Mail)); err != nil {
		d.Core.Logger().Printf("%v", err)
	}
}

// HealHeld rewrites the spool file of a held message that is missing or unreadable (damaged on disk) from memory. A
// hook holds the spool lock from its read to its drained marks, so under the lock a message is either drained
// (its tombstone is there: left alone) or still waiting; the file is never re-created for one a hook just showed.
func (d Holding) HealHeld(h *Held) {
	var bad []spool.Ref
	for seq := range h.Msgs {
		if !d.Spool.Has(seq) && !d.Spool.IsDrained(seq) {
			bad = append(bad, seq)
		}
	}
	if len(bad) == 0 {
		return
	}
	unlock, err := d.Spool.LockContext(h.lockCtx())
	if err != nil {
		d.Core.Logger().Printf("spool: %v", err)
		return
	}
	defer unlock()
	for _, seq := range bad {
		if d.Spool.IsDrained(seq) || d.Spool.Has(seq) {
			continue
		}
		ent := EntryOf(h.Msgs[seq].Mail)
		if err := d.Spool.Put(ent); err != nil {
			d.Core.Logger().Printf("spool #%s: rewrite: %v", FormatMsgRef(seq), err)
		}
	}
}

// wakeMax caps the re-wake backoff.
const wakeMax = 30 * time.Minute

// IdleWake is how long held mail waits for a hook before the first wake: cfg.IdleWake, else the IdleWake default.
func (d Holding) IdleWake() time.Duration {
	if cfg := d.Core.Config(); cfg.IdleWake > 0 {
		return cfg.IdleWake
	}
	return IdleWake
}

// WakeBackoff is how long after a wake the session is woken again if no hook has drained: base (the idle wake)
// doubled for each wake since, up to wakeMax.
func WakeBackoff(base time.Duration, wakes int) time.Duration {
	d := base
	for i := 0; i < wakes && d < wakeMax; i++ {
		d *= 2
	}
	return min(d, wakeMax)
}

// storedSize is about what the inbox stream counts for a message: its subject, headers and body. The byte backlog wake
// uses it, not the body alone: a sender's large headers count against the stream's limit too (codex H1 on #75).
func storedSize(p Pending) int { return len(p.Mail.Body) + p.Wire }
