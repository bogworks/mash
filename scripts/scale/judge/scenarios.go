package judge

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// flow is E2E-001: the mail among all endpoints, within its time.
func (r *run) flow() *outcome {
	o := r.outcome(record.E2E001)
	r.mails(record.E2E001, o)
	var first time.Time
	toEach, cross, hot, hotBox := map[string]int{}, 0, 0, ""
	for _, s := range r.plan {
		if s.Phase != record.E2E001 {
			continue
		}
		toEach[s.To]++
		if toEach[s.To] > hot {
			hot, hotBox = toEach[s.To], s.To
		}
		if r.machine[s.From] != r.machine[s.To] {
			cross++
		}
		if a := r.attempts[s.Mark]; len(a) > 0 && (first.IsZero() || a[0].at.Before(first)) {
			first = a[0].at
		}
	}
	if hot < r.p.HotMails {
		o.unmade.add("the most planned for one mailbox is %d (%s), want %d", hot, hotBox, r.p.HotMails)
	}
	if 2*cross < r.p.FlowMails {
		o.unmade.add("%d planned between machines, want at least half of %d", cross, r.p.FlowMails)
	}
	for _, s := range r.plan {
		at, ok := r.firstArrival(s)
		if s.Phase != record.E2E001 || !ok || first.IsZero() {
			continue
		}
		if at.Sub(first) > flowWithin {
			o.mail.add(late, s.Mark, s.To, "arrived at %s more than %s after the first send", s.To, flowWithin)
		}
	}
	return o
}

// wake is E2E-002: each of the idle sessions is woken by a task mail and not by the fyi that follows.
func (r *run) wake() *outcome {
	o := r.outcome(record.E2E002)
	o.data = len(r.wakes) > 0 || len(r.idles) > 0
	r.mails(record.E2E002, o)
	tasks, fyis := map[string][]record.Send{}, map[string][]record.Send{}
	var sessions []string
	for _, s := range r.plan {
		if s.Phase != record.E2E002 {
			continue
		}
		if tasks[s.To] == nil && fyis[s.To] == nil {
			sessions = append(sessions, s.To)
		}
		if s.Kind == record.Task {
			tasks[s.To] = append(tasks[s.To], s)
		} else {
			fyis[s.To] = append(fyis[s.To], s)
		}
	}
	if len(sessions) != r.p.WakeSessions {
		o.unmade.add("%d sessions are planned to get mail, want %d", len(sessions), r.p.WakeSessions)
	}
	var slowest time.Duration
	for _, ep := range sessions {
		if len(tasks[ep]) != 1 || len(fyis[ep]) != 1 {
			o.unmade.add("%s is not planned exactly one task and one fyi", ep)
			continue
		}
		slowest = max(slowest, r.session(ep, tasks[ep][0], fyis[ep][0], o))
	}
	o.summary = fmt.Sprintf("wake: %d of %d woken, slowest %s (limit %.0f); fyi woke 0 of %d",
		len(sessions), r.p.WakeSessions, secs(slowest), wakeWithin.Seconds(), r.p.WakeSessions)
	return o
}

// session holds one idle session's wakes against its two mails, and says how long after the task it was woken.
func (r *run) session(ep string, task, fyi record.Send, o *outcome) (took time.Duration) {
	t, f := r.attempts[task.Mark], r.attempts[fyi.Mark]
	if len(t) == 0 || len(f) == 0 {
		return took // already said: never sent
	}
	sent, fyiSent := t[0].at, f[0].at
	_, last, ok := r.idleBetween(ep, time.Time{}, sent)
	if !ok || !last.hookOn {
		o.unmade.mail(task.Mark, "%s was not idle with hook delivery on before the task", ep)
		return took
	}
	before := last.at
	for _, a := range r.sent {
		s, planned := r.planned[a.Mark]
		if !planned || s.To != ep || !isAccepted(a) || a.at.After(before) {
			continue
		}
		if at, got := r.firstArrival(s); !got || at.After(before) {
			o.unmade.mail(a.Mark, "%s was called idle with mail still waiting", ep)
		}
	}
	read, got := r.firstArrival(task)
	woken := false
	for _, at := range r.wakes[ep] {
		if got && at.After(read.Add(answerSlack)) {
			break // not what made the session read the task
		}
		if at.After(before) && !at.Before(sent.Add(-answerSlack)) && !at.After(sent.Add(wakeWithin)) {
			woken, took = true, at.Sub(sent)
			break
		}
	}
	if !woken {
		o.absent(task.Mark, "%s not woken within %s of the task", ep, secs(wakeWithin))
	}
	if !got {
		return took // already said: missing
	}
	again, last, ok := r.idleBetween(ep, read, fyiSent)
	if !ok || !last.hookOn {
		o.unmade.mail(fyi.Mark, "%s was not idle again with hook delivery on between reading the task and the fyi", ep)
		return took
	}
	quiet := fyiSent.Add(noWakeFor)
	for _, at := range r.wakes[ep] {
		// A wake from before the fyi was sent is not the fyi's.
		if at.After(again.at) && !at.Before(fyiSent.Add(-answerSlack)) && !at.After(quiet) {
			o.wrong.mail(fyi.Mark, "%s woken by the fyi", ep)
			break
		}
	}
	// The fyi is read after the quiet time, so the ledger is known to reach past it with the mail still waiting.
	if at, got := r.firstArrival(fyi); got && at.Before(quiet) {
		o.unmade.mail(fyi.Mark, "%s was handed the fyi before %s without a wake were over", ep, secs(noWakeFor))
	}
	return took
}

// idleBetween finds the first and the last time ep was seen idle after from and not after to.
func (r *run) idleBetween(ep string, from, to time.Time) (first, last idle, ok bool) {
	for _, i := range r.idles[ep] {
		if !i.at.After(from) || i.at.After(to) {
			continue
		}
		if !ok {
			first = i
		}
		last, ok = i, true
	}
	return first, last, ok
}

// cut is E2E-003: one machine's network is cut and restored.
func (r *run) cut() *outcome {
	o := r.outcome(record.E2E003)
	r.mails(record.E2E003, o)
	from, to, ok := r.outage(o, record.NetworkCut, record.NetworkRestore)
	if !ok {
		return o
	}
	if from.Machine > r.p.Machines {
		o.unmade.add("machine %d was cut, the profile has %d", from.Machine, r.p.Machines)
		return o
	}
	during := func(at time.Time) bool { return within(at, from, to) }
	down := func(ep string) bool { return r.machine[ep] == from.Machine }
	for _, a := range r.sent {
		if isAccepted(a) && during(a.at) && down(a.From) {
			o.unmade.mail(a.Mark, "the cut did not work: a send from %s was accepted during it", a.From)
		}
	}
	sends, tries := r.accepted(record.E2E003)
	tried, exchanged, meanwhile := map[[2]int]bool{}, map[[2]int]bool{}, 0
	for i, s := range sends {
		if !during(tries[i].at) {
			continue
		}
		at, got := r.firstArrival(s)
		switch {
		case down(s.To):
			meanwhile++
			if got && during(at) {
				o.unmade.mail(s.Mark, "%s was handed mail sent to it while cut off before the restore", s.To)
			}
		case !down(s.From):
			way := [2]int{r.machine[s.From], r.machine[s.To]}
			tried[way] = true
			if got && during(at) {
				exchanged[way] = true
			}
		}
	}
	// Not every two machines: with more than three, the plan sends round a ring of them.
	sendsOut, hears := map[int]bool{}, map[int]bool{}
	for a := 1; a <= r.p.Machines; a++ {
		for b := 1; b <= r.p.Machines; b++ {
			way := [2]int{a, b}
			if a == b || !tried[way] {
				continue
			}
			sendsOut[a], hears[b] = true, true
			if !exchanged[way] {
				o.absent("", "no mail from machine %d arrived at machine %d during the cut", a, b)
			}
		}
	}
	for m := 1; m <= r.p.Machines; m++ {
		if m == from.Machine {
			continue
		}
		if !sendsOut[m] {
			o.unmade.add("no mail was sent from machine %d to another during the cut", m)
		}
		if !hears[m] {
			o.unmade.add("no mail was sent to machine %d from another during the cut", m)
		}
	}
	if meanwhile == 0 {
		o.unmade.add("no mail was sent to machine %d during the cut", from.Machine)
	}

	var cut []string
	for _, e := range r.eps {
		if e.Machine == from.Machine {
			cut = append(cut, e.Address)
		}
	}
	// Offline: the cut machine's and no others. Online again: all of them.
	offline, bad := r.firstWho(from.at, offlineWithin, to.at, func(w who, ep string) bool {
		want := r.state(ep, w.at)
		return w.Listed[ep] == want && (!down(ep) || want == record.Offline)
	})
	switch {
	case bad != "":
		o.absent("", "mash who did not show the %d of machine %d offline and the others online within %s of the cut: %s",
			len(cut), from.Machine, secs(offlineWithin), bad)
	case offline.IsZero():
		o.unmade.add("mash who was not asked near %s after the cut", secs(offlineWithin))
	}
	online, bad := r.firstWho(to.at, onlineWithin, r.nextFault(to.at), isOnline)
	switch {
	case bad != "":
		o.absent("", "mash who did not show all %d online within %s of the restore of machine %d: %s",
			len(r.eps), secs(onlineWithin), from.Machine, bad)
	case online.IsZero():
		o.unmade.add("mash who was not asked near %s after the restore", secs(onlineWithin))
	}
	o.summary = fmt.Sprintf("cut %s: offline in %s (limit %.0f), online in %s (limit %.0f)", clock(to.at.Sub(from.at)),
		secs(offline.Sub(from.at)), offlineWithin.Seconds(), secs(online.Sub(to.at)), onlineWithin.Seconds())
	return o
}

func isOnline(w who, ep string) bool { return w.Listed[ep] == record.Online }

// within says whether at is inside an outage, clear of both its edges.
func within(at time.Time, from, to fault) bool {
	return at.After(from.at.Add(edge)) && at.Before(to.at.Add(-edge))
}

// nextFault is when the run made its next fault after at, or zero: from then on mash who says nothing about the last one.
func (r *run) nextFault(at time.Time) time.Time {
	for _, f := range r.faults {
		if f.at.After(at) {
			return f.at
		}
	}
	return time.Time{}
}

// firstWho finds the first good answer of mash who inside the limit: after from, not later than limit after it.
// Without one, bad says who was not good in an answer that shows the limit was missed: the first one after the limit,
// or the last one inside it if that came close to it. bad is "" if mash who was not asked near the limit. Answers
// from until on are not looked at, unless until is zero.
func (r *run) firstWho(from time.Time, limit time.Duration, until time.Time, good func(who, string) bool) (at time.Time, bad string) {
	end := from.Add(limit)
	for _, w := range r.whos {
		if !w.at.After(from) || (!until.IsZero() && !w.at.Before(until)) {
			continue
		}
		var not []string
		for _, e := range r.eps {
			if !good(w, e.Address) {
				not = append(not, e.Address)
			}
		}
		says := ""
		if len(not) > 0 {
			says = "wrong for " + strings.Join(not, ", ")
		}
		if w.at.After(end) {
			if says != "" {
				bad = says
			}
			break
		}
		if says == "" {
			return w.at, ""
		}
		if !w.at.Before(end.Add(-nearLimit)) {
			bad = says
		}
	}
	return time.Time{}, bad
}

// stop is E2E-004: the server is stopped and started.
func (r *run) stop() *outcome {
	o := r.outcome(record.E2E004)
	o.data = len(r.serving) > 0
	r.mails(record.E2E004, o)
	from, to, ok := r.outage(o, record.ServerStop, record.ServerStart)
	if !ok {
		return o
	}
	tried, failed := 0, 0 // tries, and mails meant to fail
	for _, s := range r.plan {
		if s.Phase != record.E2E004 {
			continue
		}
		// After the start the sessions have some time to connect again; what is meant to fail is sent before it.
		until := to.at.Add(onlineWithin)
		if s.ExpectRefused {
			until = to.at.Add(edge)
		}
		tries := r.attempts[s.Mark]
		for _, a := range tries {
			if isAccepted(a) {
				continue
			}
			if within(a.at, from, to) {
				tried++
			}
			if a.at.Before(from.at.Add(-edge)) || a.at.After(until) {
				o.wrong.mail(s.Mark, "send from %s to %s failed while the server was not stopped", s.From, s.To)
			}
			if a.Error == "" {
				o.wrong.mail(s.Mark, "send from %s failed without saying so", s.From)
			}
		}
		if s.ExpectRefused && len(tries) > 0 && !slices.ContainsFunc(tries, isAccepted) {
			failed++
		}
		if len(tries) == 0 || isAccepted(tries[0]) || s.ExpectRefused {
			continue
		}
		switch a := tries[r.answer(s)]; {
		case !isAccepted(a):
			o.absent(s.Mark, "send from %s to %s failed and was never accepted", s.From, s.To)
		case a.at.After(until):
			o.wrong.mail(s.Mark, "send from %s to %s accepted later than %s after the server start",
				s.From, s.To, secs(onlineWithin))
		}
	}
	if tried == 0 {
		o.unmade.add("no send was tried and failed while the server was stopped")
	}
	for _, a := range r.sent {
		if isAccepted(a) && within(a.at, from, to) {
			o.wrong.mail(a.Mark, "a send from %s was accepted while the server was stopped", a.From)
		}
	}
	waited, after := 0, 0
	sends, tries := r.accepted(record.E2E004)
	for i, s := range sends {
		at, got := r.firstArrival(s)
		switch {
		case !tries[i].at.After(from.at) && got && at.After(to.at):
			waited++
		case !tries[i].at.Before(to.at):
			after++
		}
	}
	if waited == 0 {
		o.unmade.add("no accepted mail was waiting unread when the server was stopped")
	}
	if after == 0 {
		o.unmade.add("no new mail was sent after the server was started")
	}
	back, bad := r.firstWho(to.at, onlineWithin, r.nextFault(to.at), isOnline)
	switch {
	case bad != "":
		o.absent("", "not all %d online within %s of the server start: %s", len(r.eps), secs(onlineWithin), bad)
	case back.IsZero():
		o.unmade.add("mash who was not asked near %s after the server start", secs(onlineWithin))
	}
	r.sameProcesses(from.at, to.at, back, o)
	o.summary = fmt.Sprintf("stop %s: %d sends failed and said so; all online in %s (limit %.0f)", clock(to.at.Sub(from.at)),
		failed, secs(back.Sub(to.at)), onlineWithin.Seconds())
	return o
}

// sameProcesses holds every look at the serving processes, from the last one before the stop until the run next stops
// or starts an endpoint, against that one. One look must be at or after the moment all were online again.
func (r *run) sameProcesses(stop, start, back time.Time, o *outcome) {
	var before map[string]string
	for _, s := range r.serving {
		if !s.at.After(stop) {
			before = s.procs
		}
	}
	if before == nil {
		o.unmade.add("the serving processes were not recorded before the stop")
		return
	}
	for _, e := range r.eps {
		if before[e.Address] == "" {
			o.unmade.add("no serving process of %s before the stop", e.Address)
		}
	}
	var until time.Time
	for _, f := range r.faults {
		if f.at.After(start) && (f.Action == record.EndpointStop || f.Action == record.EndpointStart) {
			until = f.at
			break
		}
	}
	looked := false
	for _, s := range r.serving {
		if !s.at.After(stop) || (!until.IsZero() && !s.at.Before(until)) {
			continue
		}
		looked = looked || (!back.IsZero() && !s.at.Before(back))
		if maps.Equal(before, s.procs) {
			continue
		}
		both := maps.Clone(before)
		maps.Copy(both, s.procs)
		for _, ep := range slices.Sorted(maps.Keys(both)) {
			if before[ep] != s.procs[ep] {
				o.wrong.add("the serving process of %s was restarted, replaced or gone", ep)
			}
		}
	}
	if !looked && !back.IsZero() {
		o.unmade.add("the serving processes were not recorded after all were online again")
	}
}

// waiting is E2E-005: one endpoint is off while mail is sent to it, then comes on.
func (r *run) waiting() *outcome {
	o := r.outcome(record.E2E005)
	o.data = slices.ContainsFunc(r.faults, func(f fault) bool { return f.Action == record.EndpointStop })
	n := r.mails(record.E2E005, o)
	var targets []string
	for _, s := range r.plan {
		if s.Phase == record.E2E005 && !slices.Contains(targets, s.To) {
			targets = append(targets, s.To)
		}
	}
	if len(targets) != 1 {
		o.unmade.add("the waiting mail is planned for %d endpoints, want one", len(targets))
		return o
	}
	off := targets[0]
	sends, tries := r.accepted(record.E2E005)
	if len(sends) == 0 {
		o.unmade.add("no send to %s was accepted", off)
		return o
	}
	first, last := tries[0].at, tries[0].at
	for _, a := range tries {
		if a.at.Before(first) {
			first = a.at
		}
		if a.at.After(last) {
			last = a.at
		}
	}
	var stopped, started time.Time
	for _, f := range r.faults {
		switch {
		case f.Endpoint != off:
		case f.Action == record.EndpointStop && !f.at.After(first):
			stopped, started = f.at, time.Time{}
		case f.Action == record.EndpointStart && !stopped.IsZero() && started.IsZero():
			started = f.at
		}
	}
	switch {
	case stopped.IsZero():
		o.unmade.add("%s was not stopped before the first send to it", off)
	case started.IsZero():
		o.unmade.add("%s was never started again", off)
	case started.Before(last):
		o.unmade.add("%s came on before all %d sends to it were accepted", off, len(sends))
	default:
		for _, s := range sends {
			if at, got := r.firstArrival(s); got && at.Before(started) {
				o.unmade.mail(s.Mark, "%s was handed mail while it was off", off)
			}
		}
	}
	o.summary = fmt.Sprintf("waiting: %d of %d arrived once, in order", n.arrived, n.accepted)
	return o
}

// who is E2E-006: mash who at four fixed moments, against what the run knows.
func (r *run) who() *outcome {
	o := r.outcome(record.E2E006)
	o.data = slices.ContainsFunc(r.whos, func(w who) bool { return w.Moment != record.Poll })
	// The faults that fix when each moment is. A missing one leaves the moment unproven.
	when := func(a record.Action) (at time.Time) {
		for _, f := range r.faults {
			if f.Action == a {
				return f.at
			}
		}
		return at
	}
	cut, restore := when(record.NetworkCut), when(record.NetworkRestore)
	stop, start := when(record.ServerStop), when(record.ServerStart)
	var lastMail time.Time // sent or handed over
	if len(r.sent) > 0 {
		lastMail = r.sent[len(r.sent)-1].at
	}
	if n := len(r.arrived); n > 0 && r.arrived[n-1].at.After(lastMail) {
		lastMail = r.arrived[n-1].at
	}
	healed := func(at time.Time) bool {
		return !slices.ContainsFunc(r.eps, func(e record.Endpoint) bool { return r.state(e.Address, at) != record.Online })
	}
	moments := []struct {
		moment record.Moment
		fits   func(time.Time) bool
	}{
		{record.AllUp, func(at time.Time) bool {
			return !slices.ContainsFunc(r.faults, func(f fault) bool {
				return !f.at.After(at) && f.Action != record.EndpointStart
			})
		}},
		{record.MachineCut, func(at time.Time) bool { return !cut.IsZero() && at.After(cut) && at.Before(restore) }},
		{record.ServerBack, func(at time.Time) bool {
			next := r.nextFault(start)
			return !stop.IsZero() && !start.IsZero() && at.After(start) && (next.IsZero() || at.Before(next))
		}},
		{record.End, func(at time.Time) bool {
			return !cut.IsZero() && !stop.IsZero() && at.After(restore) && at.After(start) && !at.Before(lastMail) && healed(at)
		}},
	}
	matched := 0
	for _, m := range moments {
		asked, good := false, true
		for _, w := range r.whos {
			if w.Moment != m.moment {
				continue
			}
			asked = true
			if !m.fits(w.at) {
				o.unmade.add("mash who for %s was not asked at that moment", m.moment)
				good = false
			}
			for _, e := range r.eps {
				known := r.state(e.Address, w.at)
				listed, ok := w.Listed[e.Address]
				switch {
				case w.Expected[e.Address] != known:
					o.unmade.add("at %s the run expected %q of %s, its faults say %s", m.moment, w.Expected[e.Address], e.Address, known)
				case !ok:
					o.wrong.add("at %s %s is not listed", m.moment, e.Address)
				case listed != known && !r.settled(e.Address, w.at):
					o.unmade.add("asked too early at %s", m.moment)
				case listed != known:
					o.wrong.add("at %s %s is listed %s, expected %s", m.moment, e.Address, listed, known)
				default:
					continue
				}
				good = false
			}
			if len(w.Expected) != len(r.eps) {
				o.unmade.add("at %s the run expected %d addresses, the profile has %d", m.moment, len(w.Expected), len(r.eps))
				good = false
			}
		}
		if !asked {
			o.unmade.add("mash who was not asked at %s", m.moment)
		} else if good {
			matched++
		}
	}
	o.summary = fmt.Sprintf("who: matched what was running at %d of %d checks", matched, len(moments))
	return o
}

// settled says whether mash who had its time to follow the last fault that touched the endpoint.
func (r *run) settled(address string, at time.Time) bool {
	ok := true
	for _, f := range r.faults {
		if f.at.After(at) {
			break
		}
		var limit time.Duration
		switch {
		case f.Action == record.NetworkCut && f.Machine == r.machine[address],
			f.Action == record.EndpointStop && f.Endpoint == address:
			limit = offlineWithin
		case f.Action == record.NetworkRestore && f.Machine == r.machine[address],
			f.Action == record.EndpointStart && f.Endpoint == address,
			f.Action == record.ServerStart:
			limit = onlineWithin
		default:
			continue
		}
		ok = at.Sub(f.at) > limit
	}
	return ok
}
