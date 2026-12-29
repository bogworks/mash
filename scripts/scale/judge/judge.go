// Package judge decides the six checks of a scale run from its ledger and its profile. It reads nothing else, so it
// runs the same on a real run and on a made-up one.
//
// A check is FAIL when the ledger shows something wrong: mail lost, repeated, misplaced or changed, a time limit
// missed. It is NOT RUN when it could not be made: no data at all, a ledger that is partial or cannot decide, or a
// phase the run did not finish (contract REQ-004, amendment 1). Neither is ever a PASS. Planned lines alone are not
// data: a plan says nothing about what happened.
package judge

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// The pass marks of the run.
const (
	wakeWithin    = 60 * time.Second  // E2E-002: a task mail wakes an idle session
	noWakeFor     = 120 * time.Second // E2E-002: an fyi does not
	flowWithin    = 10 * time.Minute  // E2E-001: first send to last arrival
	outageFor     = 3 * time.Minute   // E2E-003 and E2E-004: the shortest cut and stop
	offlineWithin = 90 * time.Second  // E2E-003: mash who shows the cut machine offline
	onlineWithin  = 120 * time.Second // E2E-003 and E2E-004: and online again
)

// edge is how close to the start or end of an outage an event says nothing: times are written after the fact.
const edge = 5 * time.Second

// nearLimit is how close to a time limit an answer of mash who must be to say the limit was missed.
const nearLimit = 10 * time.Second

// answerSlack is how long before the time of a send's answer the wake for it may be: the answer is timed after the
// server has the mail.
const answerSlack = 5 * time.Second

type attempt struct {
	at time.Time
	record.Attempt
}

type arrival struct {
	at time.Time
	record.Arrival
}

type fault struct {
	at time.Time
	record.Fault
}

type idle struct {
	at     time.Time
	hookOn bool
}

type serving struct {
	at    time.Time
	procs map[string]string
}

type who struct {
	at time.Time
	record.Who
}

// run is the ledger, sorted out.
type run struct {
	p       record.Profile
	eps     []record.Endpoint
	machine map[string]int // address to machine

	plan     []record.Send // in the order of the marks, the first line of each mark
	planned  map[string]record.Send
	attempts map[string][]attempt // by mark, in the order of time
	sent     []attempt            // every attempt, in the order of time
	arrivals map[string][]arrival // by mark, in the order of time
	arrived  []arrival            // every arrival, in the order of time
	faults   []fault
	wakes    map[string][]time.Time
	idles    map[string][]idle
	serving  []serving
	whos     []who

	finished []record.Phase

	broken    problems // what makes the ledger itself untrustworthy
	strays    faults   // mail handed over that nobody planned
	misorders map[record.Phase]*faults

	sumAccepted, sumArrived int // over the mails of all phases
}

// problems collects what is wrong, one line for each thing and place, with the mail numbers of that line together.
type problems struct {
	keys  []string
	mails map[string][]string
}

func (ps *problems) add(format string, a ...any) { ps.mail("", format, a...) }

// mail adds a line, or adds the mail with this mark to the line that already says the same.
func (ps *problems) mail(mark, format string, a ...any) {
	key := fmt.Sprintf(format, a...)
	if ps.mails == nil {
		ps.mails = map[string][]string{}
	}
	list, ok := ps.mails[key]
	if !ok {
		ps.keys = append(ps.keys, key)
	}
	if mark != "" {
		if n := number(mark); !slices.Contains(list, n) {
			list = append(list, n)
		}
	}
	ps.mails[key] = list
}

// merge takes over the lines of other.
func (ps *problems) merge(other *problems) {
	for _, k := range other.keys {
		ps.add("%s", k)
		ps.mails[k] = append(ps.mails[k], other.mails[k]...)
	}
}

func (ps *problems) lines() []string {
	var out []string
	for _, k := range ps.keys {
		if m := ps.mails[k]; len(m) > 0 {
			k += ": " + strings.Join(m, ", ")
		}
		out = append(out, k)
	}
	return out
}

// number is the mail number a mark stands for, such as #17, or the mark itself if it holds none.
func number(mark string) string {
	digits := mark[len(strings.TrimRight(mark, "0123456789")):]
	if n, err := strconv.Atoi(digits); err == nil {
		return "#" + strconv.Itoa(n)
	}
	return strconv.Quote(mark)
}

// faultKind is a kind of mail fault, in the order the mail line names them.
type faultKind int

const (
	missing faultKind = iota
	twice
	misdelivered
	outOfOrder
	late
	changed
	refused
	unanswered
	notRefused
	notSent
	notPlanned
	faultKinds
)

var faultNames = [faultKinds]string{
	"missing", "twice", "misdelivered", "out of order", "late", "changed", "refused", "unanswered", "not refused",
	"not sent", "not planned",
}

type faultyMail struct{ mark, to string }

// faults is what is wrong with mail, both as lines for the record and by kind for the screen.
type faults struct {
	text problems
	of   [faultKinds][]faultyMail
}

func (f *faults) add(k faultKind, mark, to, format string, a ...any) {
	f.text.mail(mark, format, a...)
	// One mail counts once for a kind; strays may have no mark to tell them apart.
	if n := len(f.of[k]); n == 0 || mark == "" || f.of[k][n-1].mark != mark {
		f.of[k] = append(f.of[k], faultyMail{mark, to})
	}
}

func (f *faults) merge(other *faults) {
	f.text.merge(&other.text)
	for k := range f.of {
		f.of[k] = append(f.of[k], other.of[k]...)
	}
}

// outcome is what one scenario's rules found.
type outcome struct {
	done    bool // the run went through to the end of the phase
	data    bool // the ledger says something happened in this scenario
	mail    faults
	wrong   problems // what else the ledger shows to be wrong
	unmade  problems // why the check could not be made
	summary string   // what to say when nothing is wrong
}

// absent says that something did not happen. That is wrong only if the run waited for it to the end.
func (o *outcome) absent(mark, format string, a ...any) {
	if o.done {
		o.wrong.mail(mark, format, a...)
		return
	}
	o.unmade.mail(mark, format, a...)
}

func (r *run) outcome(ph record.Phase) *outcome {
	return &outcome{done: slices.Contains(r.finished, ph)}
}

// Report is the six checks in the order of record.Phases and one line for the screen for each.
type Report struct {
	Checks []record.Check
	Lines  []string
}

// Judge decides the six checks. finished holds the phases the run went through to their end, waiting for their mail
// included. The events need not be sorted. A check's Detail holds everything that is wrong or lacking in it, or one
// line of what passed.
func Judge(events []record.Event, p record.Profile, finished []record.Phase) Report {
	names := [...]string{"mail", "wake", "cut", "stop", "waiting", "who"}
	out := Report{Checks: record.NewChecks()}
	checks := out.Checks
	if err := p.Validate(); err != nil {
		for i := range checks {
			checks[i].Detail = err.Error()
			out.Lines = append(out.Lines, line(record.NotRun, names[i]+": "+err.Error()))
		}
		return out
	}
	r := index(events, p, finished)
	found := []*outcome{r.flow(), r.wake(), r.cut(), r.stop(), r.waiting(), r.who()}
	anyData := slices.ContainsFunc(found, func(o *outcome) bool { return o.data })
	// The first check is the mail check of the whole run.
	var taken faults
	for _, o := range found[1:] {
		if o.data {
			taken.merge(&o.mail)
		}
	}
	taken.merge(&r.strays)
	found[0].mail.merge(&taken)
	if left := r.sumAccepted - r.sumArrived; left > 0 {
		found[0].unmade.add("%d accepted but not arrived when the run ended", left)
	}
	found[0].summary = fmt.Sprintf("mail: %d of %d arrived once, at the right mailbox, in order", r.sumArrived, r.sumAccepted)
	broken := r.broken.lines()
	for i, o := range found {
		ran := o.data || (i == 0 && (len(taken.text.keys) > 0 || (!anyData && len(broken) > 0)))
		wrong := append(o.mail.text.lines(), o.wrong.lines()...)
		var unmade []string
		if !o.done {
			unmade = append(unmade, "the run did not finish this phase")
		}
		unmade = append(append(unmade, o.unmade.lines()...), broken...)
		var text string
		switch {
		case !ran:
			checks[i].Detail = "no data"
			text = names[i] + ": no data"
		case len(wrong) > 0:
			checks[i].Status, checks[i].Detail = record.Fail, strings.Join(append(wrong, unmade...), "; ")
			text = names[i] + ": " + wrong[0]
			if i == 0 { // all that can be wrong there is mail
				text = mailLine(r.sumArrived, r.sumAccepted, &o.mail)
			}
		case len(unmade) > 0:
			checks[i].Detail = "could not be made: " + strings.Join(unmade, "; ")
			text = names[i] + ": " + unmade[0]
		default:
			checks[i].Status, checks[i].Detail = record.Pass, o.summary
			text = o.summary
		}
		out.Lines = append(out.Lines, line(checks[i].Status, text))
	}
	return out
}

func index(events []record.Event, p record.Profile, finished []record.Phase) *run {
	r := &run{
		p: p, finished: finished, eps: record.Endpoints(p), machine: map[string]int{},
		planned: map[string]record.Send{}, attempts: map[string][]attempt{}, arrivals: map[string][]arrival{},
		wakes: map[string][]time.Time{}, idles: map[string][]idle{}, misorders: map[record.Phase]*faults{},
	}
	for _, e := range r.eps {
		r.machine[e.Address] = e.Machine
	}
	events = slices.Clone(events)
	slices.SortStableFunc(events, func(a, b record.Event) int { return a.Time.Compare(b.Time) })
	for _, e := range events {
		switch {
		case e.Planned != nil:
			s := *e.Planned
			if _, ok := r.planned[s.Mark]; ok {
				r.broken.mail(s.Mark, "planned more than once")
				continue
			}
			r.planned[s.Mark] = s
			r.plan = append(r.plan, s)
		case e.Sent != nil:
			a := attempt{e.Time, *e.Sent}
			r.attempts[a.Mark] = append(r.attempts[a.Mark], a)
			r.sent = append(r.sent, a)
		case e.Arrival != nil:
			a := arrival{e.Time, *e.Arrival}
			r.arrivals[a.Mark] = append(r.arrivals[a.Mark], a)
			r.arrived = append(r.arrived, a)
		case e.Wake != nil:
			r.wakes[e.Wake.Endpoint] = append(r.wakes[e.Wake.Endpoint], e.Time)
		case e.Idle != nil:
			r.idles[e.Idle.Endpoint] = append(r.idles[e.Idle.Endpoint], idle{e.Time, e.Idle.HookOn})
		case e.Fault != nil:
			r.faults = append(r.faults, fault{e.Time, *e.Fault})
		case e.Serving != nil:
			r.serving = append(r.serving, serving{e.Time, e.Serving.Processes})
		case e.Who != nil:
			r.whos = append(r.whos, who{e.Time, *e.Who})
		default:
			r.broken.add("a ledger line holds nothing")
		}
	}
	slices.SortStableFunc(r.plan, func(a, b record.Send) int {
		return cmp.Or(cmp.Compare(len(a.Mark), len(b.Mark)), cmp.Compare(a.Mark, b.Mark))
	})
	r.integrity()
	r.order()
	return r
}

type pair struct{ from, to string }

// integrity looks for lines that do not fit each other, whatever the scenario.
func (r *run) integrity() {
	for i, s := range r.plan {
		if s.Mark != record.Mark(i+1) {
			r.broken.add("the planned mails are not numbered 1 to %d: lines are lost", len(r.plan))
			break
		}
	}
	seqs := map[pair][]record.Send{}
	for _, s := range r.plan {
		switch s.Phase {
		case record.E2E001, record.E2E002, record.E2E003, record.E2E004, record.E2E005:
		default:
			r.broken.mail(s.Mark, "planned in %s, which sends no mail", s.Phase)
		}
		for _, a := range []string{s.From, s.To} {
			if r.machine[a] == 0 {
				r.broken.mail(s.Mark, "planned with %s, which is no endpoint of the profile", a)
			}
		}
		seqs[pair{s.From, s.To}] = append(seqs[pair{s.From, s.To}], s)
	}
	done := map[pair]bool{}
	for _, first := range r.plan {
		k := pair{first.From, first.To}
		if done[k] {
			continue
		}
		done[k] = true
		list := slices.Clone(seqs[k])
		slices.SortStableFunc(list, func(a, b record.Send) int { return cmp.Compare(a.Seq, b.Seq) })
		var last time.Time
		for i, s := range list {
			if s.Seq != i+1 {
				r.broken.mail(s.Mark, "planned from %s to %s without the numbers 1, 2, 3 in order", k.from, k.to)
			}
			if a := r.attempts[s.Mark]; len(a) > 0 {
				if a[0].at.Before(last) {
					r.broken.mail(s.Mark, "sent from %s to %s before an earlier one of the plan was answered", k.from, k.to)
				}
				last = a[len(a)-1].at
			}
		}
	}
	for _, a := range r.sent {
		s, ok := r.planned[a.Mark]
		switch {
		case !ok:
			r.broken.mail(a.Mark, "sent from %s to %s without being planned", a.From, a.To)
		case a.From != s.From || a.To != s.To:
			r.broken.mail(a.Mark, "sent from %s to %s, not as planned", a.From, a.To)
		}
	}
	orders := map[string][]int{}
	var receivers []string
	for _, a := range r.arrived {
		if _, ok := r.planned[a.Mark]; !ok {
			r.strays.add(notPlanned, a.Mark, a.Receiver, "mail that was not planned handed to %s from %s", a.Receiver, a.Sender)
		}
		if _, ok := orders[a.Receiver]; !ok {
			receivers = append(receivers, a.Receiver)
		}
		orders[a.Receiver] = append(orders[a.Receiver], a.Order)
	}
	for _, rcv := range receivers {
		o := orders[rcv]
		slices.Sort(o)
		for i, n := range o {
			if n != i+1 {
				r.broken.add("the arrivals at %s are not numbered 1 to %d: lines are lost or repeated", rcv, len(o))
				break
			}
		}
	}
}

// order finds mail handed over after a later mail of the same sender to the same receiver.
func (r *run) order() {
	list := slices.Clone(r.arrived)
	slices.SortStableFunc(list, func(a, b arrival) int {
		return cmp.Or(cmp.Compare(a.Receiver, b.Receiver), cmp.Compare(a.Order, b.Order))
	})
	highest := map[pair]int{}
	seen := map[string]bool{}
	for _, a := range list {
		s, ok := r.planned[a.Mark]
		if !ok || a.Receiver != s.To || seen[a.Mark] {
			continue
		}
		seen[a.Mark] = true
		k := pair{s.From, s.To}
		if s.Seq < highest[k] {
			if r.misorders[s.Phase] == nil {
				r.misorders[s.Phase] = &faults{}
			}
			r.misorders[s.Phase].add(outOfOrder, a.Mark, s.To, "out of order at %s from %s", s.To, s.From)
			continue
		}
		highest[k] = s.Seq
	}
}

// mailCount is what a phase's mails came to.
type mailCount struct {
	planned, accepted, arrived int // planned leaves out the sends that are meant to fail
}

// answer is the place among the tries of a planned mail of the one that counts, -1 if it was never sent. A send that
// fails in E2E-004 is tried again with the same mark until it is accepted, unless it is meant to fail: what counts
// is the first try accepted, or else the last. Every other mail is sent once.
func (r *run) answer(s record.Send) int {
	tries := r.attempts[s.Mark]
	if len(tries) == 0 || s.Phase != record.E2E004 || s.ExpectRefused {
		return min(len(tries), 1) - 1
	}
	if i := slices.IndexFunc(tries, isAccepted); i >= 0 {
		return i
	}
	return len(tries) - 1
}

func isAccepted(a attempt) bool { return a.Outcome == record.Accepted }

func isRefused(a attempt) bool { return a.Outcome == record.Refused }

// mails holds a phase's sends against its arrivals. A send may fail only in E2E-004. After a
// send whose outcome is unknown the mail may be handed over once or never; after a refusal, never.
func (r *run) mails(ph record.Phase, o *outcome) mailCount {
	var n mailCount
	for _, s := range r.plan {
		if s.Phase != ph {
			continue
		}
		if !s.ExpectRefused {
			n.planned++
		}
		tries, got := r.attempts[s.Mark], r.arrivals[s.Mark]
		o.data = o.data || len(tries) > 0 || len(got) > 0
		fault := func(k faultKind, format string, a ...any) { o.mail.add(k, s.Mark, s.To, format, a...) }
		absent := func(k faultKind, format string, a ...any) {
			if o.done {
				fault(k, format, a...)
				return
			}
			o.unmade.mail(s.Mark, format, a...)
		}
		// A mail may be handed over before its send is written down, so the arrivals are read either way.
		var a attempt
		if len(tries) == 0 {
			absent(notSent, "planned from %s to %s and never sent", s.From, s.To)
		} else {
			i := r.answer(s)
			a = tries[i]
			if i != len(tries)-1 {
				o.unmade.mail(s.Mark, "send from %s to %s tried more than once", s.From, s.To)
			}
			if s.ExpectRefused && slices.ContainsFunc(tries, isAccepted) {
				fault(notRefused, "send from %s to %s accepted, it was meant to be refused", s.From, s.To)
			}
			switch {
			case isAccepted(a):
				n.accepted++
			case ph == record.E2E004:
			case isRefused(a):
				fault(refused, "send from %s to %s refused", s.From, s.To)
			default:
				fault(unanswered, "send from %s to %s got no clear answer", s.From, s.To)
			}
			if len(got) > 0 && !slices.ContainsFunc(tries, func(a attempt) bool { return !isRefused(a) }) {
				fault(refused, "handed over to %s although the send was refused", got[0].Receiver)
			}
		}
		here := 0
		for _, g := range got {
			if g.Receiver != s.To {
				fault(misdelivered, "for %s, handed to %s", s.To, g.Receiver)
				continue
			}
			here++
			if g.Sender != s.From {
				fault(changed, "shown to %s as from %s, not %s", s.To, g.Sender, s.From)
			}
			if len(tries) > 0 && g.BodySHA256 != a.BodySHA256 {
				fault(changed, "body changed on the way to %s", s.To)
			}
			if g.Kind != s.Kind {
				fault(changed, "shown to %s as %q, sent as %q", s.To, g.Kind, s.Kind)
			}
		}
		if here > 1 {
			fault(twice, "handed more than once to %s", s.To)
		}
		switch {
		case !isAccepted(a):
		case here > 0:
			n.arrived++
		default:
			absent(missing, "missing to %s", s.To)
		}
	}
	if want := r.p.Mails(ph); n.planned != want {
		o.unmade.add("the plan holds %d mails of this scenario, the profile %d", n.planned, want)
	}
	if m := r.misorders[ph]; m != nil {
		o.mail.merge(m)
	}
	r.sumAccepted += n.accepted
	r.sumArrived += n.arrived
	return n
}

// accepted returns the planned mails of a phase that the server accepted, with the try that it accepted.
func (r *run) accepted(ph record.Phase) (sends []record.Send, tries []attempt) {
	for _, s := range r.plan {
		if i := r.answer(s); s.Phase == ph && i >= 0 && isAccepted(r.attempts[s.Mark][i]) {
			sends, tries = append(sends, s), append(tries, r.attempts[s.Mark][i])
		}
	}
	return sends, tries
}

// firstArrival is when the mail was first shown to the one it was for.
func (r *run) firstArrival(s record.Send) (time.Time, bool) {
	for _, a := range r.arrivals[s.Mark] {
		if a.Receiver == s.To {
			return a.at, true
		}
	}
	return time.Time{}, false
}

// outage finds the one fault that began an outage and the one that ended it.
func (r *run) outage(o *outcome, begin, end record.Action) (from, to fault, ok bool) {
	var begins, ends []fault
	for _, f := range r.faults {
		switch f.Action {
		case begin:
			begins = append(begins, f)
		case end:
			ends = append(ends, f)
		}
	}
	o.data = o.data || len(begins)+len(ends) > 0
	if len(begins) != 1 || len(ends) != 1 {
		o.unmade.add("want one %s and one %s, got %d and %d", begin, end, len(begins), len(ends))
		return from, to, false
	}
	from, to = begins[0], ends[0]
	if from.Machine != to.Machine {
		o.unmade.add("%s of machine %d and %s of machine %d", begin, from.Machine, end, to.Machine)
		return from, to, false
	}
	if d := to.at.Sub(from.at); d < outageFor {
		o.unmade.add("%s lasted %s, not %s", begin, clock(d), clock(outageFor))
	}
	return from, to, true
}

// state is what the run knows of an endpoint at a moment, from the faults it made.
func (r *run) state(address string, at time.Time) record.State {
	cut, stopped := false, false
	for _, f := range r.faults {
		if f.at.After(at) {
			break
		}
		switch {
		case f.Action == record.NetworkCut && f.Machine == r.machine[address]:
			cut = true
		case f.Action == record.NetworkRestore && f.Machine == r.machine[address]:
			cut = false
		case f.Action == record.EndpointStop && f.Endpoint == address:
			stopped = true
		case f.Action == record.EndpointStart && f.Endpoint == address:
			stopped = false
		}
	}
	if cut || stopped {
		return record.Offline
	}
	return record.Online
}
