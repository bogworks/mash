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
	screen Screen
	log    io.Writer
	start  time.Time
	abort  context.CancelCauseFunc

	mu       sync.Mutex
	changed  chan struct{} // closed and replaced at every report
	events   []record.Event
	ledger   *record.Writer
	sessions map[string]*session
	planned  map[string]record.Send // by mark
	answered map[string]time.Time   // by mark, when the send's answer came
	accepted map[string]time.Time   // by mark
	arrived  map[string]time.Time   // by mark, first shown to the one it was for
	finished []record.Phase
	moments  int
	errorsIn int // error events of the stand-ins

	cutMachine  int // 0: none
	stopped     bool
	brokenSince time.Time
	listedOn    int
	listedAt    time.Time

	screenMu sync.Mutex
}

func newRun(p plan.Plan, w World, screen Screen, log io.Writer, ledger *record.Writer, start time.Time) *run {
	r := &run{plan: p, world: w, screen: screen, log: log, ledger: ledger, start: start,
		changed: make(chan struct{}), sessions: map[string]*session{}, planned: map[string]record.Send{},
		answered: map[string]time.Time{}, accepted: map[string]time.Time{}, arrived: map[string]time.Time{}}
	for _, e := range p.Endpoints {
		r.sessions[e.Address] = &session{}
	}
	for _, s := range p.Sends {
		r.planned[s.Mark] = s.Send
	}
	return r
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
		r.abort(fmt.Errorf("the ledger: %w", err))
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
		}
	case TurnEnded:
		s.idleAt = p.At
		s.turns++
	case SentMail:
		mark := record.FindMark(p.Mark)
		r.addLocked(record.Event{Time: p.At, Sent: &record.Attempt{Mark: mark, From: address, To: p.To, Accepted: p.OK,
			Error: rig.Redact(p.Error), BodySHA256: p.Hash}})
		r.answered[mark] = p.At
		if p.OK {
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
			r.abort(fmt.Errorf("the stand-in does not know a command: %s", rig.Redact(p.Error)))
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
	r.sessions[s.From].s.Send(s.To, plan.Body(s.Mark), s.Kind)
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

// drain waits for the answers to a phase's sends and then, up to by and at least for d, for the mail that was accepted.
// What does not come is in the ledger by its absence.
func (r *run) drain(ctx context.Context, list []plan.Send, d time.Duration, by time.Time) {
	if !r.await(ctx, answerWait, func() bool { return r.answeredLocked(list) }) {
		r.logf("not every send was answered")
	}
	if !r.await(ctx, max(d, time.Until(by)), func() bool { return r.arrivedLocked(list) }) {
		r.logf("not all mail arrived")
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

// expectedLocked is what the run knows of each endpoint, from the sessions it stopped and the machine it cut.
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
	r.listedOn, r.listedAt = 0, time.Now()
	for _, s := range listed {
		if s == record.Online {
			r.listedOn++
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

// showProgress gives the screen one row.
func (r *run) showProgress() {
	r.screenMu.Lock()
	defer r.screenMu.Unlock()
	r.mu.Lock()
	p := Progress{Elapsed: time.Since(r.start), Accepted: len(r.accepted)}
	for mark := range r.accepted {
		if _, ok := r.arrived[mark]; ok {
			p.Arrived++
		}
	}
	p.Waiting = p.Accepted - p.Arrived
	var off []string
	for _, e := range r.plan.Endpoints {
		s := r.sessions[e.Address]
		if s.shouldBeOff {
			off = append(off, e.Address)
		}
		if s.on && e.Machine != r.cutMachine && !r.stopped {
			p.Online++
		}
	}
	// A recent answer of mash who says more than the run's own count.
	if !r.stopped && r.listedAt.After(r.brokenSince) && time.Since(r.listedAt) < progressEvery {
		p.Online = r.listedOn
	}
	since := func(of time.Duration) string {
		d := int(time.Since(r.brokenSince).Seconds())
		return fmt.Sprintf("(%d:%02d of %d:%02d)", d/60, d%60, int(of.Minutes()), int(of.Seconds())%60)
	}
	switch {
	case r.cutMachine != 0:
		p.Broken = fmt.Sprintf("machine %d cut off %s", r.cutMachine, since(plan.CutFor))
	case r.stopped:
		p.Broken = "server stopped " + since(plan.StopFor)
	case len(off) > 0:
		p.Broken = strings.Join(off, ", ") + " off"
	}
	r.mu.Unlock()
	r.screen.Progress(p)
}

// fault records a fault that has taken effect and shows it.
func (r *run) fault(f record.Fault, at time.Time) {
	r.mu.Lock()
	switch f.Action {
	case record.NetworkCut:
		r.cutMachine = f.Machine
	case record.NetworkRestore:
		r.cutMachine = 0
	case record.ServerStop:
		r.stopped = true
	case record.ServerStart:
		r.stopped = false
	}
	r.brokenSince = time.Now()
	r.addLocked(record.Event{Time: at, Fault: &f})
	r.logf("%s %d %s", f.Action, f.Machine, f.Endpoint)
	r.mu.Unlock()
	r.showProgress()
}

var errNotUp = errors.New("sessions did not come up")
