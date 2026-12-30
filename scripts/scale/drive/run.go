package drive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
	"github.com/bogworks/mash/scripts/scale/screen"
)

// session is what the run knows of one endpoint.
type session struct {
	s           Session
	on          bool
	hooked      bool // this session has been shown a mail by the real hook
	idleAt      time.Time
	turns       int // how many have ended
	arrivedAt   time.Time
	shouldBeOff bool // the run stopped it
}

// run is one run's state. mu guards everything below it.
type run struct {
	plan   plan.Plan
	world  World
	screen *screen.Screen // used under screenMu
	log    io.Writer
	start  time.Time
	abort  context.CancelCauseFunc
	batch  int // how many sessions are started together; 0: all

	mu       sync.Mutex
	changed  chan struct{} // closed and replaced at every report
	events   []record.Event
	ledger   *record.Writer
	sessions map[string]*session
	planned  map[string]record.Send // by mark
	answered map[string]time.Time   // by mark, when the last answer to its send came
	answers  map[string]int         // by mark, how many tries were answered
	accepted map[string]time.Time   // by mark
	arrived  map[string]time.Time   // by mark, first shown to the one it was for
	finished []record.Phase
	moments  int
	errorsIn int    // error events of the stand-ins
	ended    string // the first session that ended by itself

	cutMachine  int // 0: none
	stopped     bool
	brokenSince time.Time // when the last fault took effect
	changedAt   time.Time // when the last step or fault began: older answers of mash who are not shown
	turning     int       // steps and faults that still wait for their answer of mash who: no row meanwhile
	listedOn    int
	askedAt     time.Time     // when the ask that gave listedOn began
	answeredAt  time.Time     // and when it was answered
	now         string        // what the run is doing, for the screen
	outageOf    time.Duration // how long the outage shown is to last; 0: none

	screenMu sync.Mutex
}

func newRun(p plan.Plan, w World, scr *screen.Screen, log io.Writer, ledger *record.Writer, start time.Time) *run {
	r := &run{plan: p, world: w, screen: scr, log: log, ledger: ledger, start: start,
		changed: make(chan struct{}), sessions: map[string]*session{}, planned: map[string]record.Send{},
		answered: map[string]time.Time{}, answers: map[string]int{}, accepted: map[string]time.Time{}, arrived: map[string]time.Time{}}
	for _, e := range p.Endpoints {
		r.sessions[e.Address] = &session{}
	}
	for _, s := range p.Sends {
		r.planned[s.Mark] = s.Send
	}
	return r
}

// mmss is a time into the run, as the log gives it.
func mmss(d time.Duration) string {
	n := int(d.Round(time.Second).Seconds())
	return fmt.Sprintf("%02d:%02d", n/60, n%60)
}

func (r *run) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(r.log, "%s %s\n", mmss(time.Since(r.start)), rig.Redact(fmt.Sprintf(format, args...)))
}

// addLocked writes one event to the ledger. A ledger that cannot be written ends the run.
func (r *run) addLocked(e record.Event) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if err := r.ledger.Append(e); err != nil {
		r.abort(stoppedBy("the ledger was not written", fmt.Errorf("the ledger: %w", err)))
		return
	}
	r.events = append(r.events, e)
}

func (r *run) add(e record.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addLocked(e)
}

// report takes what a session says happened.
func (r *run) report(address string, p Report) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[address]
	switch p.What {
	case SessionOn:
		s.on, s.hooked = true, false
	case SessionOff:
		s.on = false
		if !s.shouldBeOff {
			r.logf("%s: the session ended by itself", address)
			if r.ended == "" {
				r.ended = address
			}
		}
	case TurnEnded:
		s.idleAt = p.At
		s.turns++
	case SentMail:
		mark := record.FindMark(p.Mark)
		how, said := outcome(p), p.Error
		// The ledger holds only what mash's send tool answered. The stand-in's own account of getting no answer is for
		// the log: the sender was told nothing.
		if how != record.Accepted && !strings.HasPrefix(said, toolAnswer) {
			r.logf("%s: %s to %s: no answer from mash's send tool: %s", address, mark, p.To, said)
			said = ""
		}
		r.addLocked(record.Event{Time: p.At, Sent: &record.Attempt{Mark: mark, From: address, To: p.To, Outcome: how,
			Error: rig.Redact(said), BodySHA256: p.Hash}})
		r.answered[mark] = p.At
		r.answers[mark]++
		if how == record.Accepted {
			r.accepted[mark] = p.At
		}
	case Arrived:
		mark := record.FindMark(p.Mark)
		r.addLocked(record.Event{Time: p.At, Arrival: &record.Arrival{Receiver: address, Sender: p.From, Mark: mark,
			BodySHA256: p.Hash, Order: p.Order, How: record.How(p.Via), Kind: record.Kind(p.Kind)}})
		s.arrivedAt = p.At
		s.hooked = s.hooked || record.How(p.Via) == record.ByHook
		if _, ok := r.arrived[mark]; !ok && r.planned[mark].To == address {
			r.arrived[mark] = p.At
		}
	case Woken:
		r.addLocked(record.Event{Time: p.At, Wake: &record.Wake{Endpoint: address}})
	case Trouble:
		r.errorsIn++
		r.logf("%s: %s", address, p.Error)
		if strings.Contains(p.Error, "unknown command") {
			r.abort(stoppedBy("a test session lacks a command",
				fmt.Errorf("the stand-in does not know a command: %s", rig.Redact(p.Error))))
		}
	}
	close(r.changed)
	r.changed = make(chan struct{})
}

// await waits until cond, which is called under mu, holds. It gives up after d or when ctx ends.
func (r *run) await(ctx context.Context, d time.Duration, cond func() bool) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		r.mu.Lock()
		ok, changed := cond(), r.changed
		r.mu.Unlock()
		if ok {
			return true
		}
		select {
		case <-changed:
		case <-t.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// sleepUntil waits for a moment; it is false when ctx ended first.
func sleepUntil(ctx context.Context, at time.Time) bool {
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-t.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (r *run) sends(ph record.Phase) []plan.Send {
	var out []plan.Send
	for _, s := range r.plan.Sends {
		if s.Phase == ph {
			out = append(out, s)
		}
	}
	return out
}

func (r *run) issue(s plan.Send) {
	r.sessions[s.From].s.Send(s.To, s.Mark, plan.Body(s.Mark), s.Kind)
}

// sendAll issues the sends in their order, each at base plus its offset less from.
func (r *run) sendAll(ctx context.Context, list []plan.Send, base time.Time, from time.Duration) {
	for _, s := range list {
		if !sleepUntil(ctx, base.Add(s.At-from)) {
			return
		}
		r.issue(s)
	}
}

// sendUntilTaken is sendAll for the mail of a server that is coming back: a send that is refused, or whose outcome is
// unknown, goes again, with the same mark and send id, until it is accepted or by has passed. Each try is its own line
// of the ledger. The later mail of a sender to a receiver is held until the one before it is accepted, so one that
// never is takes those after it with it. It returns when no send is left to be tried.
func (r *run) sendUntilTaken(ctx context.Context, list []plan.Send, base time.Time, from time.Duration, by time.Time) {
	type pair struct{ from, to string }
	byPair := map[pair][]plan.Send{}
	for _, s := range list {
		k := pair{s.From, s.To}
		byPair[k] = append(byPair[k], s)
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, mine := range byPair {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, s := range mine {
				if !sleepUntil(ctx, base.Add(s.At-from)) || !r.tryUntil(ctx, s, by) {
					return
				}
			}
		}()
	}
}

// tryUntil sends s and, while a try is refused or unknown, sends it again, no try beginning after by. It is true once
// the send is accepted. A try of which the stand-in reports nothing within answerWait is the last.
func (r *run) tryUntil(ctx context.Context, s plan.Send, by time.Time) bool {
	for {
		r.mu.Lock()
		before := r.answers[s.Mark]
		r.mu.Unlock()
		r.issue(s)
		if !r.await(ctx, answerWait, func() bool { return r.answers[s.Mark] > before }) {
			return false
		}
		r.mu.Lock()
		_, taken := r.accepted[s.Mark]
		r.mu.Unlock()
		if taken {
			return true
		}
		next := time.Now().Add(retryEvery)
		if next.After(by) || !sleepUntil(ctx, next) {
			return false
		}
	}
}

// answeredLocked says whether every send of the list has its answer.
func (r *run) answeredLocked(list []plan.Send) bool {
	return !slices.ContainsFunc(list, func(s plan.Send) bool { _, ok := r.answered[s.Mark]; return !ok })
}

func (r *run) arrivedLocked(list []plan.Send) bool {
	return !slices.ContainsFunc(list, func(s plan.Send) bool {
		_, sent := r.accepted[s.Mark]
		_, got := r.arrived[s.Mark]
		return sent && !got
	})
}

// overdue warns on the screen of the sends of the list that were accepted and have not arrived.
func (r *run) overdue(list []plan.Send) {
	r.screenMu.Lock()
	defer r.screenMu.Unlock()
	r.mu.Lock()
	var late []record.Send
	for _, s := range list {
		_, sent := r.accepted[s.Mark]
		if _, got := r.arrived[s.Mark]; sent && !got {
			late = append(late, s.Send)
		}
	}
	r.mu.Unlock()
	r.screen.Overdue(time.Since(r.start), late)
}

// drain waits for the answers to a phase's sends and then, up to by and at least for d, for the mail that was accepted.
// What does not come is in the ledger by its absence.
func (r *run) drain(ctx context.Context, list []plan.Send, d time.Duration, by time.Time) {
	if !r.await(ctx, answerWait, func() bool { return r.answeredLocked(list) }) {
		r.logf("not every send was answered")
	}
	if !r.await(ctx, max(d, time.Until(by)), func() bool { return r.arrivedLocked(list) }) {
		r.logf("not all mail arrived")
		if ctx.Err() == nil {
			r.overdue(list)
		}
	}
}

// finish records that a phase ran through to its end.
func (r *run) finish(ctx context.Context, ph record.Phase) {
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finished = append(r.finished, ph)
	r.logf("%s ran to its end", ph)
}

// expectedLocked is what the run knows of each endpoint, from the sessions it stopped and the machine it cut off.
func (r *run) expectedLocked() map[string]record.State {
	out := map[string]record.State{}
	for _, e := range r.plan.Endpoints {
		out[e.Address] = record.Online
		if e.Machine == r.cutMachine || r.sessions[e.Address].shouldBeOff {
			out[e.Address] = record.Offline
		}
	}
	return out
}

// ask asks mash who once and records the answer. good says that it listed all as expected.
func (r *run) ask(ctx context.Context, moment record.Moment) (answered, good bool) {
	cctx, cancel := context.WithTimeout(ctx, whoWait)
	defer cancel()
	asked := time.Now()
	listed, err := r.world.Who(cctx)
	if err != nil {
		if ctx.Err() == nil {
			r.logf("%v", err)
		}
		return false, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	expected := r.expectedLocked()
	r.addLocked(record.Event{Who: &record.Who{Moment: moment, Listed: listed, Expected: expected}})
	good = true
	for a, want := range expected {
		good = good && listed[a] == want
	}
	// An answer to an ask from before the last change, or older than the one held, says nothing for the screen.
	if !asked.Before(r.changedAt) && !asked.Before(r.askedAt) {
		r.listedOn, r.askedAt, r.answeredAt = 0, asked, time.Now()
		for _, s := range listed {
			if s == record.Online {
				r.listedOn++
			}
		}
	}
	return true, good
}

// watch asks mash who after a change made at from until all are as expected, and again just before the limit. It
// gives up at twice the limit, or at until when that is set, and returns when no answer is still to come.
func (r *run) watch(ctx context.Context, from time.Time, limit time.Duration, until time.Time) {
	giveUp := from.Add(2 * limit)
	if !until.IsZero() && until.Before(giveUp) {
		giveUp = until
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	good := make(chan struct{})
	var once sync.Once
	ask := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := r.ask(ctx, record.Poll); ok {
				once.Do(func() { close(good) })
			}
		}()
	}
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		ask()
		select {
		case <-good:
			if at := from.Add(limit - beforeLimit); time.Now().Before(at) && (until.IsZero() || at.Before(until)) {
				if sleepUntil(ctx, at) {
					ask()
				}
			}
			return
		case <-ctx.Done():
			return
		case <-tick.C:
			if !time.Now().Before(giveUp) {
				r.logf("mash who did not show all as expected")
				return
			}
		}
	}
}

// moment asks mash who for one of the four fixed moments, which is recorded once.
func (r *run) moment(ctx context.Context, m record.Moment) {
	for range 3 {
		if answered, _ := r.ask(ctx, m); answered {
			r.mu.Lock()
			r.moments++
			r.mu.Unlock()
			return
		}
		if !sleepUntil(ctx, time.Now().Add(pollEvery)) {
			return
		}
	}
}

var (
	errNotUp        = errors.New("sessions did not come up")
	errSessionEnded = errors.New("a session ended by itself")
)
