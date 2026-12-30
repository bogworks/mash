package judge

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/bogworks/mash/scripts/scale/record"
)

var base = time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)

func at(sec float64) time.Time { return base.Add(time.Duration(sec * float64(time.Second))) }

// The made-up run's machine that is cut off, and the endpoint that is off (by its place in the list).
const (
	cutMachine = 3
	offIndex   = 1
)

type ledger struct {
	eps    []record.Endpoint
	events []record.Event
	n      int
	seq    map[pair]int
}

func (l *ledger) add(sec float64, e record.Event) {
	e.Time = at(sec)
	l.events = append(l.events, e)
}

func body(mark string) string { return record.BodySHA256("made up " + mark) }

// mail plans and sends one mail; arrive < 0 leaves it without an arrival.
func (l *ledger) mail(ph record.Phase, from, to int, kind record.Kind, sent, arrive float64) string {
	l.n++
	mark := record.Mark(l.n)
	f, t := l.eps[from].Address, l.eps[to].Address
	l.seq[pair{f, t}]++
	l.add(0, record.Event{Planned: &record.Send{Mark: mark, From: f, To: t, Phase: ph, Kind: kind, Seq: l.seq[pair{f, t}],
		ExpectRefused: arrive < 0}})
	a := record.Attempt{Mark: mark, From: f, To: t, Outcome: record.Accepted, BodySHA256: body(mark)}
	if arrive < 0 {
		a.Outcome, a.Error = record.Refused, "no server"
	}
	l.add(sent, record.Event{Sent: &a})
	if arrive >= 0 {
		l.add(arrive, record.Event{Arrival: &record.Arrival{Receiver: t, Sender: f, Mark: mark, BodySHA256: body(mark),
			Order: 1, How: record.ByHook, Kind: kind}})
	}
	return mark
}

func (l *ledger) fault(sec float64, f record.Fault) { l.add(sec, record.Event{Fault: &f}) }

func (l *ledger) who(sec float64, m record.Moment, offline func(record.Endpoint) bool) {
	listed := map[string]record.State{}
	for _, e := range l.eps {
		listed[e.Address] = record.Online
		if offline != nil && offline(e) {
			listed[e.Address] = record.Offline
		}
	}
	l.add(sec, record.Event{Who: &record.Who{Moment: m, Listed: listed, Expected: maps.Clone(listed)}})
}

func (l *ledger) serving(sec float64) {
	procs := map[string]string{}
	for i, e := range l.eps {
		procs[e.Address] = fmt.Sprintf("%d@100", 1000+i)
	}
	l.add(sec, record.Event{Serving: &record.Serving{Processes: procs}})
}

// renumber gives each receiver's arrivals the order of their times.
func renumber(events []record.Event) []record.Event {
	slices.SortStableFunc(events, func(a, b record.Event) int { return a.Time.Compare(b.Time) })
	count := map[string]int{}
	for i, e := range events {
		if e.Arrival != nil {
			a := *e.Arrival
			count[a.Receiver]++
			a.Order = count[a.Receiver]
			events[i].Arrival = &a
		}
	}
	return events
}

// good is a whole made-up run of the standard profile that passes.
func good() []record.Event {
	p := record.Standard()
	l := &ledger{eps: record.Endpoints(p), seq: map[pair]int{}}
	n := len(l.eps)
	down := func(e record.Endpoint) bool { return e.Machine == cutMachine }
	l.who(-10, record.AllUp, nil)

	for i := range p.FlowMails { // E2E-001
		sent := float64(i) * 0.28
		if i < p.HotMails {
			l.mail(record.E2E001, 1+i%10, 0, record.Task, sent, sent+1)
			continue
		}
		from := i % n
		l.mail(record.E2E001, from, (from+50)%n, record.Task, sent, sent+1)
	}
	for i := range p.WakeSessions { // E2E-002
		ep := 2 + i
		idle := func(sec float64) {
			l.add(sec, record.Event{Idle: &record.Idle{Endpoint: l.eps[ep].Address, HookOn: true}})
		}
		idle(700)
		l.mail(record.E2E002, 20+i, ep, record.Task, 710, 757)
		l.add(756, record.Event{Wake: &record.Wake{Endpoint: l.eps[ep].Address}})
		idle(760)
		l.mail(record.E2E002, 20+i, ep, record.FYI, 800, 930)
	}
	l.fault(1000, record.Fault{Action: record.NetworkCut, Machine: cutMachine}) // E2E-003
	for i := range p.CutMails / 2 {
		sent := 1010 + float64(i)
		from, to := i%30, 34+i%30 // machines 1 and 2
		if i%2 == 1 {
			from, to = to, from
		}
		l.mail(record.E2E003, from, to, record.Task, sent, sent+1)
		l.mail(record.E2E003, i%30, 67+i%33, record.Task, sent, 1185+float64(i)*0.1)
	}
	l.who(1060, record.Poll, down)
	l.who(1100, record.MachineCut, down)
	l.fault(1180, record.Fault{Action: record.NetworkRestore, Machine: cutMachine})
	l.who(1200, record.Poll, nil)

	l.serving(1400) // E2E-004
	for i := range 20 {
		l.mail(record.E2E004, i, i+1, record.Task, 1410+float64(i), 1640+float64(i)*0.1)
	}
	l.fault(1430, record.Fault{Action: record.ServerStop})
	for i := range 10 {
		l.mail(record.E2E004, 20+i, 21+i, record.Task, 1440+float64(i), -1)
	}
	l.fault(1620, record.Fault{Action: record.ServerStart})
	for i := range p.StopMails - 20 {
		sent := 1650 + float64(i)
		l.mail(record.E2E004, 40+i, 41+i, record.Task, sent, sent+1)
	}
	l.who(1660, record.Poll, nil)
	l.serving(1700)
	l.who(1750, record.ServerBack, nil)

	off := l.eps[offIndex].Address
	l.fault(1800, record.Fault{Action: record.EndpointStop, Endpoint: off}) // E2E-005
	for i := range p.WaitingMails {
		l.mail(record.E2E005, 12+i%10, offIndex, record.Task, 1810+float64(i)*0.4, 1960+float64(i)*0.1)
	}
	l.fault(1950, record.Fault{Action: record.EndpointStart, Endpoint: off})
	l.who(2100, record.End, nil)
	return renumber(l.events)
}

// judged is the checks of a run that went through every phase.
func judged(events []record.Event, p record.Profile) []record.Check {
	return Judge(events, p, record.Phases()).Checks
}

func statuses(checks []record.Check) (out []record.Status) {
	for _, c := range checks {
		out = append(out, c.Status)
	}
	return out
}

func TestGoodLedgerPasses(t *testing.T) {
	events := good()
	// The order of the events given does not matter.
	rand.Shuffle(len(events), func(i, j int) { events[i], events[j] = events[j], events[i] })
	checks := judged(events, record.Standard())
	for i, c := range checks {
		if c.ID != record.Phases()[i] || c.Status != record.Pass {
			t.Errorf("%s: %s: %s", c.ID, c.Status, c.Detail)
		}
		t.Logf("%s %s %s", c.Status, c.ID, c.Detail)
	}
	if v := record.Verdict(checks); v != record.Passed {
		t.Fatalf("verdict %s", v)
	}
}

func TestEmptyAndTruncated(t *testing.T) {
	for _, c := range judged(nil, record.Standard()) {
		if c.Status != record.NotRun {
			t.Errorf("empty ledger: %s %s", c.ID, c.Status)
		}
	}
	events := good()
	var planOnly []record.Event
	for _, e := range events {
		if e.Planned != nil {
			planOnly = append(planOnly, e)
		}
	}
	if got := judged(planOnly, record.Standard()); slices.ContainsFunc(statuses(got), func(s record.Status) bool {
		return s != record.NotRun
	}) {
		t.Errorf("a plan alone: %v", statuses(got))
	}
	cuts := []int{1, len(events) - 1}
	for i := 50; i < len(events); i += 211 {
		cuts = append(cuts, i)
	}
	for _, n := range cuts {
		if v := record.Verdict(judged(events[:n], record.Standard())); v == record.Passed {
			t.Errorf("the first %d of %d lines pass", n, len(events))
		}
	}
}

func TestOtherProfileNeverPassesOnThisLedger(t *testing.T) {
	p := record.Standard()
	p.Endpoints = 500
	if v := record.Verdict(judged(good(), p)); v != record.Failed {
		t.Errorf("verdict %s", v)
	}
	p.Machines = 0
	got := Judge(good(), p, record.Phases())
	for i, c := range got.Checks {
		if c.Status != record.NotRun || !strings.HasPrefix(got.Lines[i], "NOT RUN  ") {
			t.Errorf("invalid profile: %s %q", c.Status, got.Lines[i])
		}
	}
}

// The helpers that spoil a good ledger.

func markOf(events []record.Event, ph record.Phase, pick func(record.Send) bool) string {
	for _, e := range events {
		if s := e.Planned; s != nil && s.Phase == ph && (pick == nil || pick(*s)) {
			return s.Mark
		}
	}
	panic("no such mail")
}

func drop(events []record.Event, what func(record.Event) bool) []record.Event {
	return slices.DeleteFunc(events, what)
}

func arrivalOf(mark string) func(record.Event) bool {
	return func(e record.Event) bool { return e.Arrival != nil && e.Arrival.Mark == mark }
}

func find(events []record.Event, what func(record.Event) bool) int {
	i := slices.IndexFunc(events, what)
	if i < 0 {
		panic("no such line")
	}
	return i
}

func arrivalAt(events []record.Event, mark string, sec float64) []record.Event {
	events[find(events, arrivalOf(mark))].Time = at(sec)
	return renumber(events)
}

func sentAt(events []record.Event, mark string, sec float64) []record.Event {
	events[find(events, func(e record.Event) bool { return e.Sent != nil && e.Sent.Mark == mark })].Time = at(sec)
	return events
}

func faultAt(events []record.Event, a record.Action, sec float64) []record.Event {
	events[find(events, func(e record.Event) bool { return e.Fault != nil && e.Fault.Action == a })].Time = at(sec)
	return events
}

func whoAt(events []record.Event, sec float64) *record.Who {
	return events[find(events, func(e record.Event) bool { return e.Who != nil && e.Time.Equal(at(sec)) })].Who
}

func isWho(sec float64) func(record.Event) bool {
	return func(e record.Event) bool { return e.Who != nil && e.Time.Equal(at(sec)) }
}

// readdress sends one mail somewhere else, consistently in the plan, the send and the arrival.
func readdress(events []record.Event, mark, to string) []record.Event {
	for _, e := range events {
		switch {
		case e.Planned != nil && e.Planned.Mark == mark:
			e.Planned.To = to
		case e.Sent != nil && e.Sent.Mark == mark:
			e.Sent.To = to
		case e.Arrival != nil && e.Arrival.Mark == mark:
			e.Arrival.Receiver = to
		}
	}
	return renumber(events)
}

// What a spoiled ledger shows as something that did not happen: wrong only if the run waited for it.
var absences = []string{
	"mail dropped", "shown only as a notice", "planned send left out", "not woken", "woken late", "woken after it read the task",
	"the others exchange nothing one way", "the others' mail is shown before the cut",
	"one too many offline", "still offline after the restore", "another machine offline after the restore",
	"not all back in time",
}

func TestSpoiledLedgers(t *testing.T) {
	const (
		s1 = record.E2E001
		s2 = record.E2E002
		s3 = record.E2E003
		s4 = record.E2E004
		s5 = record.E2E005
		s6 = record.E2E006
	)
	eps := record.Endpoints(record.Standard())
	addr := func(i int) string { return eps[i].Address }
	session := addr(2)
	toSession := func(k record.Kind) func(record.Send) bool {
		return func(s record.Send) bool { return s.To == session && s.Kind == k }
	}
	toDown := func(s record.Send) bool { return s.To == addr(67) }
	type spoil = func([]record.Event) []record.Event
	cases := []struct {
		name  string
		check record.Phase
		want  record.Status
		say   string
		spoil spoil
	}{
		// The cases of the contract's coverage table.
		{"mail dropped", s1, record.Fail, "missing to " + addr(0) + ": #1, #2", func(ev []record.Event) []record.Event {
			return renumber(drop(drop(ev, arrivalOf(record.Mark(1))), arrivalOf(record.Mark(2))))
		}},
		{"mail doubled", s1, record.Fail, "handed more than once to " + addr(0) + ": #1", func(ev []record.Event) []record.Event {
			return renumber(append(ev, ev[find(ev, arrivalOf(record.Mark(1)))]))
		}},
		{"mail swapped", s1, record.Fail, "out of order at " + addr(0) + " from " + addr(1) + ": #1", func(ev []record.Event) []record.Event {
			i, j := find(ev, arrivalOf(record.Mark(1))), find(ev, arrivalOf(record.Mark(11)))
			ev[i].Time, ev[j].Time = ev[j].Time, ev[i].Time
			return renumber(ev)
		}},
		{"wrong endpoint", s1, record.Fail, "for " + addr(0) + ", handed to " + addr(9), func(ev []record.Event) []record.Event {
			ev[find(ev, arrivalOf(record.Mark(1)))].Arrival.Receiver = addr(9)
			return renumber(ev)
		}},
		{"late", s1, record.Fail, "after the first send: #2000", func(ev []record.Event) []record.Event {
			return arrivalAt(ev, record.Mark(2000), 601)
		}},
		{"shown only as a notice", s1, record.Fail, "missing to " + addr(0) + ": #1", func(ev []record.Event) []record.Event {
			i := find(ev, arrivalOf(record.Mark(1)))
			ev[i] = record.Event{Time: ev[i].Time, Wake: &record.Wake{Endpoint: addr(0)}}
			return renumber(ev)
		}},
		{"planned send left out", s5, record.Fail, "never sent", func(ev []record.Event) []record.Event {
			m := markOf(ev, s5, nil)
			return renumber(drop(ev, func(e record.Event) bool {
				return (e.Sent != nil && e.Sent.Mark == m) || (e.Arrival != nil && e.Arrival.Mark == m)
			}))
		}},
		{"one check skipped", s6, record.NotRun, "no data", func(ev []record.Event) []record.Event {
			return drop(ev, func(e record.Event) bool { return e.Who != nil && e.Who.Moment != record.Poll })
		}},

		{"plan short", s1, record.NotRun, "the plan holds 1999 mails", func(ev []record.Event) []record.Event {
			m := record.Mark(2000)
			return renumber(drop(ev, func(e record.Event) bool {
				return (e.Planned != nil && e.Planned.Mark == m) || (e.Sent != nil && e.Sent.Mark == m) ||
					(e.Arrival != nil && e.Arrival.Mark == m)
			}))
		}},
		{"body changed", s1, record.Fail, "body changed", func(ev []record.Event) []record.Event {
			ev[find(ev, arrivalOf(record.Mark(1)))].Arrival.BodySHA256 = body("other")
			return ev
		}},
		{"kind changed", s2, record.Fail, `shown to ` + session + ` as "task", sent as "fyi"`, func(ev []record.Event) []record.Event {
			ev[find(ev, arrivalOf(markOf(ev, s2, toSession(record.FYI))))].Arrival.Kind = record.Task
			return ev
		}},
		{"sender changed", s1, record.Fail, "shown to", func(ev []record.Event) []record.Event {
			ev[find(ev, arrivalOf(record.Mark(1)))].Arrival.Sender = addr(9)
			return ev
		}},
		{"mail nobody planned", s1, record.Fail, "not planned handed to", func(ev []record.Event) []record.Event {
			a := *ev[find(ev, arrivalOf(record.Mark(1)))].Arrival
			a.Mark = ""
			return renumber(append(ev, record.Event{Time: at(5), Arrival: &a}))
		}},
		{"arrival line lost", s4, record.NotRun, "are not numbered", func(ev []record.Event) []record.Event {
			return append(drop(ev, arrivalOf(record.Mark(1))), record.Event{})[:len(ev)-1]
		}},
		{"sent twice", s1, record.NotRun, "tried more than once", func(ev []record.Event) []record.Event {
			return append(ev, ev[find(ev, func(e record.Event) bool { return e.Sent != nil })])
		}},
		{"send refused", s1, record.Fail, "refused", func(ev []record.Event) []record.Event {
			ev[find(ev, func(e record.Event) bool { return e.Sent != nil })].Sent.Outcome = record.Refused
			return ev
		}},
		{"sent out of the plan's order", s1, record.NotRun, "before an earlier one", func(ev []record.Event) []record.Event {
			return sentAt(ev, record.Mark(11), -1)
		}},
		{"too few to one mailbox", s1, record.NotRun, "the most planned for one mailbox", func(ev []record.Event) []record.Event {
			var gone []string
			for i := range 25 {
				gone = append(gone, record.Mark(i+1))
			}
			return renumber(drop(ev, func(e record.Event) bool {
				return (e.Planned != nil && slices.Contains(gone, e.Planned.Mark)) ||
					(e.Sent != nil && slices.Contains(gone, e.Sent.Mark)) ||
					(e.Arrival != nil && slices.Contains(gone, e.Arrival.Mark))
			}))
		}},
		{"planned for a stranger", s1, record.NotRun, "no endpoint of the profile", func(ev []record.Event) []record.Event {
			return readdress(ev, record.Mark(1), "bob.g1.n001")
		}},

		{"not woken", s2, record.Fail, session + " not woken", func(ev []record.Event) []record.Event {
			return drop(ev, func(e record.Event) bool { return e.Wake != nil && e.Wake.Endpoint == session })
		}},
		{"woken late", s2, record.Fail, session + " not woken", func(ev []record.Event) []record.Event {
			ev[find(ev, func(e record.Event) bool { return e.Wake != nil && e.Wake.Endpoint == session })].Time = at(771)
			return ev
		}},
		{"woken after it read the task", s2, record.Fail, session + " not woken", func(ev []record.Event) []record.Event {
			ev[find(ev, func(e record.Event) bool { return e.Wake != nil && e.Wake.Endpoint == session })].Time = at(762.001)
			return ev
		}},
		{"woken by the fyi", s2, record.Fail, session + " woken by the fyi", func(ev []record.Event) []record.Event {
			return append(ev, record.Event{Time: at(919), Wake: &record.Wake{Endpoint: session}})
		}},
		{"hook off", s2, record.NotRun, "was not idle with hook delivery on", func(ev []record.Event) []record.Event {
			ev[find(ev, func(e record.Event) bool { return e.Idle != nil && e.Idle.Endpoint == session })].Idle.HookOn = false
			return ev
		}},
		{"idle with mail waiting", s2, record.NotRun, "called idle with mail still waiting", func(ev []record.Event) []record.Event {
			m := markOf(ev, s1, func(s record.Send) bool { return s.To == session })
			return arrivalAt(ev, m, 705)
		}},
		{"not idle again", s2, record.NotRun, "was not idle again", func(ev []record.Event) []record.Event {
			return drop(ev, func(e record.Event) bool { return e.Idle != nil && e.Idle.Endpoint == session && e.Time.Equal(at(760)) })
		}},
		{"fyi read inside the quiet time", s2, record.NotRun, "without a wake were over", func(ev []record.Event) []record.Event {
			return arrivalAt(ev, markOf(ev, s2, toSession(record.FYI)), 850)
		}},
		{"hook off at the last look before the task", s2, record.NotRun, "was not idle with hook delivery on", func(ev []record.Event) []record.Event {
			return append(ev, record.Event{Time: at(709), Idle: &record.Idle{Endpoint: session}})
		}},
		{"hook off at the last look before the fyi", s2, record.NotRun, "was not idle again", func(ev []record.Event) []record.Event {
			return append(ev, record.Event{Time: at(799), Idle: &record.Idle{Endpoint: session}})
		}},
		{"nine sessions", s2, record.NotRun, "9 sessions are planned", func(ev []record.Event) []record.Event {
			return renumber(drop(ev, func(e record.Event) bool {
				return (e.Planned != nil && e.Planned.Phase == s2 && e.Planned.To == session) ||
					(e.Arrival != nil && e.Arrival.Receiver == session && e.Time.After(at(700)) && e.Time.Before(at(1000)))
			}))
		}},

		{"never restored", s3, record.NotRun, "want one network-cut and one network-restore", func(ev []record.Event) []record.Event {
			return drop(ev, func(e record.Event) bool { return e.Fault != nil && e.Fault.Action == record.NetworkRestore })
		}},
		{"short cut", s3, record.NotRun, "lasted", func(ev []record.Event) []record.Event {
			return faultAt(ev, record.NetworkRestore, 1179)
		}},
		{"accepted from the cut machine", s3, record.NotRun, "the cut did not work", func(ev []record.Event) []record.Event {
			from := func(s record.Send) bool { return s.From == addr(70) }
			return sentAt(ev, markOf(ev, s1, from), 1050)
		}},
		{"handed over during the cut", s3, record.NotRun, "while cut off before the restore", func(ev []record.Event) []record.Event {
			return arrivalAt(ev, markOf(ev, s3, toDown), 1090)
		}},
		{"the others exchange nothing one way", s3, record.Fail, "from machine 2 arrived at machine 1", func(ev []record.Event) []record.Event {
			for _, e := range ev {
				if a := e.Arrival; a != nil && e.Time.After(at(1000)) && e.Time.Before(at(1180)) && slices.ContainsFunc(eps[34:67],
					func(x record.Endpoint) bool { return x.Address == a.Sender }) {
					i := find(ev, arrivalOf(a.Mark))
					ev[i].Time = at(1190)
				}
			}
			return renumber(ev)
		}},
		{"the others' mail is shown before the cut", s3, record.Fail, "from machine 1 arrived at machine 2", func(ev []record.Event) []record.Event {
			for _, e := range ev {
				if a := e.Arrival; a != nil && e.Time.After(at(1000)) && e.Time.Before(at(1180)) {
					ev[find(ev, arrivalOf(a.Mark))].Time = at(990)
				}
			}
			return renumber(ev)
		}},
		{"offline not seen", s3, record.NotRun, "not asked near 90 s after the cut", func(ev []record.Event) []record.Event {
			return drop(drop(ev, isWho(1060)), func(e record.Event) bool { return e.Who != nil && e.Who.Moment == record.MachineCut })
		}},
		{"offline seen late", s3, record.NotRun, "not asked near 90 s after the cut", func(ev []record.Event) []record.Event {
			ev[find(ev, isWho(1060))].Time = at(1095)
			return ev
		}},
		{"one too many offline", s3, record.Fail, "wrong for " + addr(0), func(ev []record.Event) []record.Event {
			whoAt(ev, 1060).Listed[addr(0)] = record.Offline
			ev[find(ev, isWho(1060))].Time = at(1085)
			return ev
		}},
		{"still offline after the restore", s3, record.Fail, "did not show all 100 online", func(ev []record.Event) []record.Event {
			whoAt(ev, 1200).Listed[addr(70)] = record.Offline
			ev[find(ev, isWho(1200))].Time = at(1295)
			return ev
		}},
		{"another machine offline after the restore", s3, record.Fail, "restore of machine 3: wrong for " + addr(0), func(ev []record.Event) []record.Event {
			whoAt(ev, 1200).Listed[addr(0)] = record.Offline
			ev[find(ev, isWho(1200))].Time = at(1295)
			return ev
		}},
		{"online late", s3, record.NotRun, "not asked near 120 s after the restore", func(ev []record.Event) []record.Event {
			ev[find(ev, isWho(1200))].Time = at(1301)
			return ev
		}},

		{"no refused send", s4, record.NotRun, "no send was tried and failed", func(ev []record.Event) []record.Event {
			var marks []string
			for _, e := range ev {
				if e.Sent != nil && e.Sent.Outcome != record.Accepted {
					marks = append(marks, e.Sent.Mark)
				}
			}
			return drop(ev, func(e record.Event) bool {
				return (e.Planned != nil && slices.Contains(marks, e.Planned.Mark)) || (e.Sent != nil && e.Sent.Outcome != record.Accepted)
			})
		}},
		{"refused without saying", s4, record.Fail, "without saying so", func(ev []record.Event) []record.Event {
			ev[find(ev, func(e record.Event) bool { return e.Sent != nil && e.Sent.Outcome != record.Accepted })].Sent.Error = ""
			return ev
		}},
		{"accepted while stopped", s4, record.Fail, "accepted while the server was stopped", func(ev []record.Event) []record.Event {
			return faultAt(ev, record.ServerStop, 1400.5)
		}},
		{"planned lines lost", s4, record.NotRun, "are not numbered 1 to 2459", func(ev []record.Event) []record.Event {
			m := ev[find(ev, func(e record.Event) bool { return e.Sent != nil && e.Sent.Outcome != record.Accepted })].Sent.Mark
			return drop(ev, func(e record.Event) bool {
				return (e.Planned != nil && e.Planned.Mark == m) || (e.Sent != nil && e.Sent.Mark == m)
			})
		}},
		{"meant to be refused, handed over", s4, record.Fail, "although the send was refused", func(ev []record.Event) []record.Event {
			s := ev[find(ev, func(e record.Event) bool { return e.Sent != nil && e.Sent.Outcome != record.Accepted })].Sent
			return renumber(append(ev, record.Event{Time: at(1650), Arrival: &record.Arrival{Receiver: s.To, Sender: s.From,
				Mark: s.Mark, BodySHA256: s.BodySHA256, How: record.ByHook, Kind: record.Task}}))
		}},
		{"meant to be refused, accepted after the start", s4, record.Fail, "accepted, it was meant to be refused", func(ev []record.Event) []record.Event {
			i := find(ev, func(e record.Event) bool { return e.Sent != nil && e.Sent.Outcome != record.Accepted })
			ev[i].Time, ev[i].Sent.Outcome, ev[i].Sent.Error = at(1650), record.Accepted, ""
			s := ev[i].Sent
			return renumber(append(ev, record.Event{Time: at(1651), Arrival: &record.Arrival{Receiver: s.To, Sender: s.From,
				Mark: s.Mark, BodySHA256: s.BodySHA256, How: record.ByHook, Kind: record.Task}}))
		}},
		{"meant to be refused, in another phase", s5, record.Fail, "accepted, it was meant to be refused", func(ev []record.Event) []record.Event {
			ev[find(ev, func(e record.Event) bool { return e.Planned != nil && e.Planned.Phase == s5 })].Planned.ExpectRefused = true
			return ev
		}},
		{"process replaced", s4, record.Fail, "serving process of " + addr(3), func(ev []record.Event) []record.Event {
			ev[find(ev, func(e record.Event) bool { return e.Serving != nil && e.Time.Equal(at(1700)) })].Serving.Processes[addr(3)] = "9@900"
			return ev
		}},
		{"processes not seen after", s4, record.NotRun, "not recorded after", func(ev []record.Event) []record.Event {
			return drop(ev, func(e record.Event) bool { return e.Serving != nil && e.Time.Equal(at(1700)) })
		}},
		{"not all back in time", s4, record.Fail, "not all 100 online", func(ev []record.Event) []record.Event {
			whoAt(ev, 1660).Listed[addr(3)] = record.Offline
			ev[find(ev, isWho(1660))].Time = at(1735)
			return ev
		}},
		{"nothing waiting at the stop", s4, record.NotRun, "was waiting unread", func(ev []record.Event) []record.Event {
			for i, e := range ev {
				if a := e.Arrival; a != nil && e.Time.After(at(1600)) && e.Time.Before(at(1645)) {
					ev[i].Time = at(1429.9)
				}
			}
			return renumber(ev)
		}},

		{"came on early", s5, record.NotRun, "came on before all 300", func(ev []record.Event) []record.Event {
			return faultAt(ev, record.EndpointStart, 1900)
		}},
		{"never off", s5, record.NotRun, "was not stopped before", func(ev []record.Event) []record.Event {
			return faultAt(ev, record.EndpointStop, 1850)
		}},
		{"handed over while off", s5, record.NotRun, "while it was off", func(ev []record.Event) []record.Event {
			return arrivalAt(ev, markOf(ev, s5, nil), 1900)
		}},

		{"mail planned where none is sent", s6, record.NotRun, "planned in E2E-006, which sends no mail: #2461", func(ev []record.Event) []record.Event {
			m := record.Mark(2461)
			return append(ev,
				record.Event{Time: at(0), Planned: &record.Send{Mark: m, From: addr(3), To: addr(90), Phase: s6, Kind: record.Task, Seq: 1}},
				record.Event{Time: at(2099), Sent: &record.Attempt{Mark: m, From: addr(3), To: addr(90), Outcome: record.Accepted, BodySHA256: body(m)}})
		}},
		{"listed wrongly", s6, record.Fail, addr(4) + " is listed offline, expected online", func(ev []record.Event) []record.Event {
			whoAt(ev, 1750).Listed[addr(4)] = record.Offline
			return ev
		}},
		{"not listed", s6, record.Fail, addr(4) + " is not listed", func(ev []record.Event) []record.Event {
			delete(whoAt(ev, 2100).Listed, addr(4))
			return ev
		}},
		{"expectation taken from the answer", s6, record.NotRun, "its faults say online", func(ev []record.Event) []record.Event {
			w := whoAt(ev, -10)
			w.Listed[addr(4)], w.Expected[addr(4)] = record.Offline, record.Offline
			return ev
		}},
		{"a moment not asked", s6, record.NotRun, "not asked at server-back", func(ev []record.Event) []record.Event {
			return drop(ev, isWho(1750))
		}},
		{"a moment at the wrong time", s6, record.NotRun, "not asked at that moment", func(ev []record.Event) []record.Event {
			ev[find(ev, isWho(2100))].Time = at(1500)
			return ev
		}},
		{"server back asked after the next fault", s6, record.NotRun, "server-back was not asked at that moment", func(ev []record.Event) []record.Event {
			ev[find(ev, isWho(1750))].Time = at(2090)
			return ev
		}},
		{"the end asked before the last mail arrived", s6, record.NotRun, "end was not asked at that moment", func(ev []record.Event) []record.Event {
			ev[find(ev, isWho(2100))].Time = at(1989.8)
			return ev
		}},
		{"a wrong answer is not asked again", s6, record.Fail, "is listed offline", func(ev []record.Event) []record.Event {
			i := find(ev, isWho(2100))
			w := *ev[i].Who
			w.Listed = maps.Clone(w.Listed)
			w.Listed[addr(4)] = record.Offline
			return append(ev, record.Event{Time: at(2090), Who: &w})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			checks := judged(c.spoil(good()), record.Standard())
			got := checks[slices.Index(record.Phases(), c.check)]
			if got.Status != c.want || !strings.Contains(got.Detail, c.say) {
				t.Errorf("%s is %s %.600q, want %s with %q", c.check, got.Status, got.Detail, c.want, c.say)
			}
			if record.Verdict(checks) == record.Passed {
				t.Error("the run passes")
			}
			// The same ledger from a run that finished no phase.
			want := c.want
			if slices.Contains(absences, c.name) {
				want = record.NotRun
			}
			cut := Judge(c.spoil(good()), record.Standard(), nil).Checks[slices.Index(record.Phases(), c.check)]
			if cut.Status != want {
				t.Errorf("unfinished: %s is %s %.600q, want %s", c.check, cut.Status, cut.Detail, want)
			}
		})
	}
}

// A check that could not be made gives no verdict either way; something wrong in it still fails it.
func TestCouldNotBeMade(t *testing.T) {
	unasked := func() []record.Event {
		return drop(good(), func(e record.Event) bool { return e.Who != nil && e.Who.Moment == record.End })
	}
	checks := judged(unasked(), record.Standard())
	if c := checks[5]; c.Status != record.NotRun || !strings.HasPrefix(c.Detail, "could not be made: ") {
		t.Errorf("%s %q", c.Status, c.Detail)
	}
	if v := record.Verdict(checks); v != record.CouldNotDecide {
		t.Errorf("verdict %s", v)
	}
	events := unasked()
	whoAt(events, 1750).Listed["alice.g1.n001"] = record.Offline
	if c := judged(events, record.Standard())[5]; c.Status != record.Fail || !strings.Contains(c.Detail, "not asked at end") {
		t.Errorf("%s %q", c.Status, c.Detail)
	}
}

// A long list is complete in Detail, with every mail number.
func TestDetailIsWhole(t *testing.T) {
	events := drop(good(), func(e record.Event) bool { return e.Arrival != nil && e.Arrival.Receiver == "alice.g1.n001" })
	got := judged(events, record.Standard())[0].Detail
	for i := 1; i <= record.Standard().HotMails; i++ {
		if !strings.Contains(got+",", fmt.Sprintf("#%d,", i)) {
			t.Fatalf("#%d is not named in %.300q", i, got)
		}
	}
}

// An interrupted run never blames mash for what was still under way, and passes nothing it did not finish.
func TestInterrupted(t *testing.T) {
	ends := []float64{600, 990, 1300, 1760, 2050, 2100} // when good() is through with each phase
	all := good()
	for stop := -5.0; stop <= 2100; stop += 6.5 {
		var events []record.Event
		for _, e := range all {
			if e.Planned != nil || !e.Time.After(at(stop)) {
				events = append(events, e)
			}
		}
		var finished []record.Phase
		for i, end := range ends {
			if end <= stop {
				finished = append(finished, record.Phases()[i])
			}
		}
		for _, c := range Judge(events, record.Standard(), finished).Checks {
			if c.Status == record.Fail || (c.Status == record.Pass && !slices.Contains(finished, c.ID)) {
				t.Fatalf("stopped at %v: %s %s %.300q", stop, c.ID, c.Status, c.Detail)
			}
		}
	}
	for _, c := range Judge(all, record.Standard(), nil).Checks {
		if c.Status != record.NotRun || !strings.Contains(c.Detail, "did not finish") {
			t.Errorf("unfinished: %s %s %q", c.ID, c.Status, c.Detail)
		}
	}
}

// A send refused while the sessions connect again is tried again with the same mark, and must be accepted in time.
func TestRefusedWhileReconnecting(t *testing.T) {
	from := record.Endpoints(record.Standard())[40].Address
	// The first send after the start, at 1650, is refused at the given times. It is accepted at the last one, or never.
	tried := func(accepted float64, refused ...float64) []record.Event {
		ev := good()
		m := markOf(ev, record.E2E004, func(s record.Send) bool { return s.From == from })
		i := find(ev, func(e record.Event) bool { return e.Sent != nil && e.Sent.Mark == m })
		no := *ev[i].Sent
		no.Outcome, no.Error = record.Refused, "no server"
		if accepted > 0 {
			ev[i].Time = at(accepted)
			ev = arrivalAt(ev, m, accepted+1)
		} else {
			ev = renumber(drop(ev, func(e record.Event) bool { return arrivalOf(m)(e) || (e.Sent != nil && e.Sent.Mark == m) }))
		}
		for _, sec := range refused {
			a := no
			ev = append(ev, record.Event{Time: at(sec), Sent: &a})
		}
		return ev
	}
	silent := tried(1655, 1650)
	silent[len(silent)-1].Sent.Error = ""
	again := tried(1650, 1655)
	for _, c := range []struct {
		name   string
		events []record.Event
		want   record.Status
		say    string
	}{
		{"accepted at the third try", tried(1660, 1650, 1655), record.Pass, ""},
		{"accepted at the limit", tried(1740, 1650, 1655), record.Pass, ""},
		{"accepted past the limit", tried(1740.001, 1650, 1655), record.Fail, "accepted later than 120 s after the server start"},
		{"accepted at its first try, at the limit", tried(1740), record.Pass, ""},
		{"accepted at its first try, past the limit", tried(1740.001), record.Fail, "accepted later than 120 s after the server start"},
		{"never accepted", tried(0, 1650, 1655), record.Fail, "failed and was never accepted"},
		{"refused past the limit", tried(0, 1650, 1740.001), record.Fail, "failed while the server was not stopped"},
		{"one refusal does not say so", silent, record.Fail, "without saying so"},
		{"tried again after it was accepted", again, record.NotRun, "tried more than once"},
	} {
		got := Judge(c.events, record.Standard(), record.Phases())
		if got.Checks[3].Status != c.want || !strings.Contains(got.Checks[3].Detail, c.say) {
			t.Errorf("%s: %s %.300q", c.name, got.Checks[3].Status, got.Checks[3].Detail)
		}
		if c.want == record.Pass && !strings.HasPrefix(got.Lines[0], "PASS     mail: 2450 of 2450 ") {
			t.Errorf("%s: %q", c.name, got.Lines[0])
		}
	}
	// A run that ended before the send was tried again blames nothing on mash.
	if got := Judge(tried(0, 1650), record.Standard(), record.Phases()[:3]).Checks[3]; got.Status != record.NotRun {
		t.Errorf("under way: %s %.300q", got.Status, got.Detail)
	}
	// What is meant to be refused is tried once.
	ev := good()
	no := *ev[find(ev, func(e record.Event) bool { return e.Sent != nil && e.Sent.Outcome != record.Accepted })].Sent
	if got := check(append(ev, record.Event{Time: at(1500), Sent: &no}), record.E2E004); got.Status != record.NotRun {
		t.Errorf("meant to be refused, tried twice: %s %.300q", got.Status, got.Detail)
	}
}

// A send that is told "may or may not have been delivered" while the server is stopped may arrive once or never.
func TestUnknownOutcome(t *testing.T) {
	const s4 = record.E2E004
	// unknown gives a send, picked by its sender, an unknown outcome, and its mail these arrivals.
	unknown := func(ev []record.Event, ph record.Phase, from int, arrivals ...float64) []record.Event {
		address := record.Endpoints(record.Standard())[from].Address
		m := markOf(ev, ph, func(s record.Send) bool { return s.From == address })
		a := ev[find(ev, func(e record.Event) bool { return e.Sent != nil && e.Sent.Mark == m })].Sent
		a.Outcome, a.Error = record.Unknown, "timed out; it may or may not have been delivered"
		ev = drop(ev, arrivalOf(m))
		for _, sec := range arrivals {
			ev = append(ev, record.Event{Time: at(sec), Arrival: &record.Arrival{Receiver: a.To, Sender: a.From, Mark: m,
				BodySHA256: a.BodySHA256, How: record.ByHook, Kind: record.Task}})
		}
		return renumber(ev)
	}
	all := good() // the ten sends meant to fail, from the endpoints 20 to 29
	for i := range 10 {
		if i%2 == 0 {
			all = unknown(all, s4, 20+i, 1645)
		} else {
			all = unknown(all, s4, 20+i)
		}
	}
	silent := unknown(good(), s4, 20)
	silent[find(silent, func(e record.Event) bool { return e.Sent != nil && e.Sent.Outcome == record.Unknown })].Sent.Error = ""
	// The first send after the start, from the endpoint 40 at 1650, tried again at 1655 with this outcome.
	again := func(second record.Outcome, arrivals ...float64) []record.Event {
		ev := unknown(good(), s4, 40, arrivals...)
		a := *ev[find(ev, func(e record.Event) bool { return e.Sent != nil && e.Sent.Outcome == record.Unknown })].Sent
		if a.Outcome = second; second == record.Accepted {
			a.Error = ""
		}
		return append(ev, record.Event{Time: at(1655), Sent: &a})
	}
	refused := unknown(good(), s4, 40, 1651)
	refused[find(refused, func(e record.Event) bool { return e.Sent != nil && e.Sent.Outcome == record.Unknown })].Sent.Outcome = record.Refused
	for _, c := range []struct {
		name   string
		events []record.Event
		check  int
		want   record.Status
		say    string
		not    string
	}{
		{"some arrive, some never", all, 3, record.Pass, "stop 3:10: 10 sends failed and said so; all online", ""},
		{"arrives twice", unknown(good(), s4, 20, 1645, 1646), 3, record.Fail, "handed more than once", ""},
		{"does not say so", silent, 3, record.Fail, "failed without saying so", ""},
		{"accepted at the second try", again(record.Accepted, 1656), 3, record.Pass, "", ""},
		{"arrived from the first try, accepted at the second", again(record.Accepted, 1652), 3, record.Pass, "", ""},
		{"both tries arrive", again(record.Accepted, 1652, 1656), 3, record.Fail, "handed more than once", ""},
		{"accepted at the second try, never arrives", again(record.Accepted), 3, record.Fail, "missing to", ""},
		{"refused at the second try, arrived from the first", again(record.Refused, 1652), 3, record.Fail,
			"failed and was never accepted", "although the send was refused"},
		{"refused, and arrives", refused, 3, record.Fail, "although the send was refused", ""},
		{"with the server running", unknown(good(), record.E2E001, 5, 3), 0, record.Fail, "got no clear answer", "although"},
	} {
		got := Judge(c.events, record.Standard(), record.Phases())
		d := got.Checks[c.check]
		if d.Status != c.want || !strings.Contains(d.Detail, c.say) || (c.not != "" && strings.Contains(d.Detail, c.not)) {
			t.Errorf("%s: %s %.300q", c.name, d.Status, d.Detail)
		}
		if c.want == record.Pass && !strings.HasPrefix(got.Lines[0], "PASS     mail: 2450 of 2450 ") {
			t.Errorf("%s: %q", c.name, got.Lines[0])
		}
	}
}

// Mail still under way in a later phase keeps the check of the whole run's mail from passing.
func TestUnderWayInALaterPhase(t *testing.T) {
	ev := good()
	m := markOf(ev, record.E2E005, nil)
	got := Judge(renumber(drop(ev, arrivalOf(m))), record.Standard(), record.Phases()[:4])
	want := "NOT RUN  mail: 1 accepted but not arrived when the run ended"
	if got.Checks[0].Status != record.NotRun || got.Lines[0] != want {
		t.Errorf("%s %q", got.Checks[0].Status, got.Lines[0])
	}
}

// The wake line says how long the slowest took, whichever session it was.
func TestSlowestWake(t *testing.T) {
	for i := 2; i <= 11; i += 9 {
		ev := good()
		ep := record.Endpoints(record.Standard())[i].Address
		ev[find(ev, func(e record.Event) bool { return e.Wake != nil && e.Wake.Endpoint == ep })].Time = at(758)
		want := "PASS     wake: 10 of 10 woken, slowest 48 s (limit 60); fyi woke 0 of 10"
		if got := Judge(ev, record.Standard(), record.Phases()).Lines[1]; got != want {
			t.Errorf("%s: %q", ep, got)
		}
	}
}

func check(events []record.Event, ph record.Phase) record.Check {
	return judged(events, record.Standard())[slices.Index(record.Phases(), ph)]
}

func TestWholeRunMailCheck(t *testing.T) {
	want := func(name string, events []record.Event, st ...record.Status) {
		t.Helper()
		if got := statuses(judged(events, record.Standard())); !slices.Equal(got, st) {
			t.Errorf("%s: %v, want %v", name, got, st)
		}
	}
	const p, f, n = record.Pass, record.Fail, record.NotRun
	ev := good()
	a := *ev[find(ev, arrivalOf(record.Mark(1)))].Arrival
	a.Mark = ""
	want("stray", renumber(append(ev, record.Event{Time: at(5), Arrival: &a})), f, p, p, p, p, p)
	ev = good()
	m := markOf(ev, record.E2E003, nil)
	want("missing in the cut", renumber(drop(ev, arrivalOf(m))), f, p, f, p, p, p)
	want("unmade elsewhere", faultAt(good(), record.NetworkRestore, 1179.999), p, p, n, p, p, p)
	ev = good()
	ev = append(ev, ev[find(ev, func(e record.Event) bool { return e.Planned != nil })])
	want("untrustworthy", ev, n, n, n, n, n, n)
}

func TestEdges(t *testing.T) {
	sentOf := func(ev []record.Event, what func(record.Event) bool) string { return ev[find(ev, what)].Sent.Mark }
	refused := func(e record.Event) bool { return e.Sent != nil && e.Sent.Outcome != record.Accepted }
	// An accepted send from the machine that is cut off, moved to the given time.
	cutOff := func(sec float64) []record.Event {
		ev := good()
		from := record.Endpoints(record.Standard())[70].Address
		return sentAt(ev, markOf(ev, record.E2E001, func(s record.Send) bool { return s.From == from }), sec)
	}
	for sec, say := range map[float64]bool{1005: false, 1005.001: true, 1174.999: true, 1175: false} {
		c := check(cutOff(sec), record.E2E003)
		if got := strings.Contains(c.Detail, "the cut did not work"); got != say || c.Status == record.Fail {
			t.Errorf("accepted from the cut machine at %v: %s %.200q", sec, c.Status, c.Detail)
		}
	}
	// The last accepted send before the stop is at 1429, the first one after the start at 1650.
	for _, c := range []struct {
		action record.Action
		sec    float64
		wrong  bool
	}{
		{record.ServerStop, 1424, false}, {record.ServerStop, 1423.999, true},
		{record.ServerStart, 1655, false}, {record.ServerStart, 1655.001, true},
	} {
		got := check(faultAt(good(), c.action, c.sec), record.E2E004)
		if strings.Contains(got.Detail, "accepted while the server was stopped") != c.wrong {
			t.Errorf("%s at %v: %s %.200q", c.action, c.sec, got.Status, got.Detail)
		}
	}
	for sec, wrong := range map[float64]bool{1424.999: true, 1425: false, 1625: false, 1625.001: true} {
		ev := good()
		got := check(sentAt(ev, sentOf(ev, refused), sec), record.E2E004)
		if strings.Contains(got.Detail, "failed while the server was not stopped") != wrong ||
			(got.Status == record.Fail) != wrong {
			t.Errorf("refused at %v: %s %.200q", sec, got.Status, got.Detail)
		}
	}
	for sec, counts := range map[float64]bool{1435: false, 1435.001: true, 1614.999: true, 1615: false} {
		ev := good()
		for i, e := range ev {
			if refused(e) {
				ev[i].Time = at(sec)
			}
		}
		got := check(ev, record.E2E004)
		if strings.Contains(got.Detail, "no send was tried and failed") == counts {
			t.Errorf("all refused at %v: %s %.200q", sec, got.Status, got.Detail)
		}
	}
}

type answer struct {
	sec  float64
	good bool
}

func TestTimeLimits(t *testing.T) {
	eps := record.Endpoints(record.Standard())
	// ask replaces the answers of mash who between from and to by the given ones. A bad one has one endpoint wrong.
	ask := func(from, to float64, down func(record.Endpoint) bool, answers []answer) []record.Event {
		ev := drop(good(), func(e record.Event) bool { return e.Who != nil && e.Time.After(at(from)) && e.Time.Before(at(to)) })
		l := &ledger{eps: eps, events: ev}
		for _, a := range answers {
			l.who(a.sec, record.Poll, down)
			if !a.good {
				w := l.events[len(l.events)-1].Who
				// One of the cut machine's where only those are looked at.
				wrong := eps[0]
				if down == nil {
					wrong = eps[70]
				}
				w.Listed[wrong.Address] = record.Offline
			}
		}
		l.serving(1760)
		return l.events
	}
	down := func(e record.Endpoint) bool { return e.Machine == cutMachine }
	for _, lim := range []struct {
		name     string
		ph       record.Phase
		from, to float64
		down     func(record.Endpoint) bool
		end      float64
	}{
		{"offline", record.E2E003, 1000, 1180, down, 1090},
		{"online after the restore", record.E2E003, 1180, 1430, nil, 1300},
		{"online after the start", record.E2E004, 1620, 1800, nil, 1740},
	} {
		end := lim.end
		for _, c := range []struct {
			name    string
			answers []answer
			want    record.Status
		}{
			{"good at the limit", []answer{{end, true}}, record.Pass},
			{"good just after", []answer{{end + 0.001, true}}, record.NotRun},
			{"bad near the limit", []answer{{end - 10, false}}, record.Fail},
			{"bad too early", []answer{{end - 10.001, false}}, record.NotRun},
			{"bad early and after", []answer{{end - 40, false}, {end + 5, false}}, record.Fail},
			{"bad early, good after", []answer{{end - 40, false}, {end + 5, true}}, record.NotRun},
			{"bad first after", []answer{{end + 5, false}}, record.Fail},
			{"only the first after counts", []answer{{end + 5, true}, {end + 6, false}}, record.NotRun},
		} {
			got := check(ask(lim.from, lim.to, lim.down, c.answers), lim.ph)
			if got.Status != c.want {
				t.Errorf("%s, %s: %s %.300q, want %s", lim.name, c.name, got.Status, got.Detail, c.want)
			}
		}
	}
	// The first answer after the limit comes during the next outage: it says nothing about the last one.
	ev := ask(1180, 1430, nil, nil)
	ev = append(ev, record.Event{Time: at(1500), Who: &record.Who{Moment: record.Poll, Listed: map[string]record.State{}}})
	if got := check(ev, record.E2E003); got.Status != record.NotRun || !strings.Contains(got.Detail, "not asked near 120 s after the restore") {
		t.Errorf("answer in the next outage: %s %.300q", got.Status, got.Detail)
	}
	// What mash who says after the restore says nothing about the cut.
	got := check(ask(1000, 1180, nil, []answer{{1185, true}}), record.E2E003)
	if got.Status != record.NotRun {
		t.Errorf("answer after the restore: %s %.300q", got.Status, got.Detail)
	}
	for sec, want := range map[float64]record.Status{600: record.Pass, 600.001: record.Fail} {
		if got := check(arrivalAt(good(), record.Mark(2000), sec), record.E2E001); got.Status != want {
			t.Errorf("last arrival at %v: %s", sec, got.Status)
		}
	}
	for sec, want := range map[float64]record.Status{770: record.Pass, 770.001: record.Fail} {
		ev := good()
		session := eps[2].Address
		ev[find(ev, func(e record.Event) bool { return e.Wake != nil && e.Wake.Endpoint == session })].Time = at(sec)
		ev[find(ev, func(e record.Event) bool { return e.Idle != nil && e.Time.Equal(at(760)) && e.Idle.Endpoint == session })].Time = at(780)
		task := markOf(ev, record.E2E002, func(s record.Send) bool { return s.To == session && s.Kind == record.Task })
		ev = arrivalAt(ev, task, 771)
		if got := check(ev, record.E2E002); got.Status != want {
			t.Errorf("woken at %v: %s %.300q", sec, got.Status, got.Detail)
		}
	}
	// The fyi is sent at 800.
	for sec, want := range map[float64]record.Status{794.999: record.Pass, 795: record.Fail, 920: record.Fail, 920.001: record.Pass} {
		ev := append(good(), record.Event{Time: at(sec), Wake: &record.Wake{Endpoint: eps[2].Address}})
		if got := check(ev, record.E2E002); got.Status != want {
			t.Errorf("woken again at %v: %s %.300q", sec, got.Status, got.Detail)
		}
	}
	for sec, want := range map[float64]record.Status{1180: record.Pass, 1179.999: record.NotRun} {
		if got := check(faultAt(good(), record.NetworkRestore, sec), record.E2E003); got.Status != want {
			t.Errorf("restored at %v: %s %.300q", sec, got.Status, got.Detail)
		}
	}
}

func TestAskedTooEarly(t *testing.T) {
	eps := record.Endpoints(record.Standard())
	for _, c := range []struct {
		name     string
		was, now float64 // the moment of the answer in good(), and where it is moved
		endpoint int
		listed   record.State
		want     record.Status
	}{
		{"server start, at the limit", 1750, 1740, 4, record.Offline, record.NotRun},
		{"server start, past it", 1750, 1740.001, 4, record.Offline, record.Fail},
		{"cut, at the limit", 1100, 1090, 70, record.Online, record.NotRun},
		{"cut, past it", 1100, 1090.001, 70, record.Online, record.Fail},
		{"endpoint start, at the limit", 2100, 2070, offIndex, record.Offline, record.NotRun},
		{"endpoint start, past it", 2100, 2070.001, offIndex, record.Offline, record.Fail},
		{"not listed", 1750, 1621, 4, "", record.Fail},
	} {
		ev := good()
		w := whoAt(ev, c.was)
		if c.listed == "" {
			delete(w.Listed, eps[c.endpoint].Address)
		} else {
			w.Listed[eps[c.endpoint].Address] = c.listed
		}
		ev[find(ev, isWho(c.was))].Time = at(c.now)
		got := check(ev, record.E2E006)
		if got.Status != c.want || (c.want == record.NotRun && !strings.Contains(got.Detail, "asked too early at ")) {
			t.Errorf("%s: %s %.300q, want %s", c.name, got.Status, got.Detail, c.want)
		}
	}
	r := &run{machine: map[string]int{"a": 1}, faults: []fault{
		{at(0), record.Fault{Action: record.NetworkCut, Machine: 1}},
		{at(200), record.Fault{Action: record.NetworkRestore, Machine: 1}},
		{at(400), record.Fault{Action: record.EndpointStop, Endpoint: "a"}},
	}}
	for sec, want := range map[float64]bool{320: false, 320.001: true, 490: false, 490.001: true} {
		if got := r.settled("a", at(sec)); got != want {
			t.Errorf("settled at %v: %v", sec, got)
		}
	}
}

func wantLines(t *testing.T, events []record.Event, want ...string) {
	t.Helper()
	got := Judge(events, record.Standard(), record.Phases()).Lines
	if len(got) != 6 {
		t.Fatalf("%d lines", len(got))
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("line %d:\n got %q\nwant %q", i+1, got[i], w)
		}
	}
}

func TestLines(t *testing.T) {
	passed := []string{
		"PASS     mail: 2450 of 2450 arrived once, at the right mailbox, in order",
		"PASS     wake: 10 of 10 woken, slowest 46 s (limit 60); fyi woke 0 of 10",
		"PASS     cut 3:00: offline in 60 s (limit 90), online in 20 s (limit 120)",
		"PASS     stop 3:10: 10 sends failed and said so; all online in 40 s (limit 120)",
		"PASS     waiting: 300 of 300 arrived once, in order",
		"PASS     who: matched what was running at 4 of 4 checks",
	}
	wantLines(t, good(), passed...)
	wantLines(t, renumber(drop(good(), arrivalOf(record.Mark(1)))),
		"FAIL     mail: 2449 of 2450 arrived; 1 missing: alice.g1.n001 #1")
	dropped := func(n int) []record.Event {
		ev := good()
		for i := range n {
			ev = drop(ev, arrivalOf(record.Mark(i+1)))
		}
		return renumber(ev)
	}
	wantLines(t, dropped(9), "FAIL     mail: 2441 of 2450 arrived; 9 missing: alice.g1.n001 #1, #2 and 7 more")
	ev := dropped(50)
	ev = renumber(append(ev, ev[find(ev, arrivalOf(record.Mark(100)))]))
	wantLines(t, ev, "FAIL     mail: 2400 of 2450 arrived; 50 missing, 1 twice: see the record", passed[1])
	wantLines(t, nil,
		"NOT RUN  mail: no data", "NOT RUN  wake: no data", "NOT RUN  cut: no data",
		"NOT RUN  stop: no data", "NOT RUN  waiting: no data", "NOT RUN  who: no data")
	// A FAIL line shows what is wrong, not what could not be made.
	ev = faultAt(good(), record.NetworkRestore, 1179)
	whoAt(ev, 1200).Listed["alice.g1.n001"] = record.Offline
	ev = renumber(drop(ev, arrivalOf(markOf(ev, record.E2E003, nil))))
	if got := Judge(ev, record.Standard(), record.Phases()).Lines[2]; !strings.HasPrefix(got, "FAIL     cut: missing to ") {
		t.Errorf("%q", got)
	}
}

func TestLinesFit(t *testing.T) {
	long := strings.Repeat("very.long.address.", 20)
	for name, bad := range map[string]string{
		"long": long, "words": strings.Repeat("a b ", 50), "control": "x\n\x1b[31mred\r\t\u2028\u202e" + long,
		"wide": strings.Repeat("\u6f22", 90), "bytes": "\xff\xfe" + long, "short": "b\nc",
	} {
		for how, spoil := range map[string]func([]record.Event){
			"addresses": func(ev []record.Event) {
				for _, e := range ev {
					switch {
					case e.Planned != nil:
						e.Planned.To = bad + e.Planned.To
					case e.Fault != nil && e.Fault.Endpoint != "":
						e.Fault.Endpoint = bad
					}
				}
			},
			"arrivals": func(ev []record.Event) {
				for _, e := range ev {
					if a := e.Arrival; a != nil {
						a.Receiver, a.Sender, a.Kind = bad, bad, record.Kind(bad)
					}
				}
			},
			"marks": func(ev []record.Event) {
				for _, e := range ev {
					if e.Arrival != nil {
						e.Arrival.Mark = bad
					}
				}
			},
		} {
			ev := good()
			spoil(ev)
			for _, finished := range [][]record.Phase{nil, record.Phases()} {
				for _, l := range Judge(ev, record.Standard(), finished).Lines {
					if width(l) > 80 || strings.ContainsFunc(l, func(c rune) bool { return !unicode.IsPrint(c) }) {
						t.Errorf("%s in %s: %d columns %q", name, how, width(l), l)
					}
				}
			}
		}
	}
	for n := range 120 {
		f := &faults{}
		for i := range n + 1 {
			f.add(faultKind(n%int(faultKinds)), record.Mark(i+1), long[:n%40], "x")
		}
		if got := line(record.Fail, mailLine(123456789, 987654321, f)); width(got) > 80 {
			t.Errorf("%d: %q", n, got)
		}
	}
	for text, want := range map[string]string{
		strings.Repeat("a", 71):     strings.Repeat("a", 71),
		strings.Repeat("a", 72):     strings.Repeat("a", 68) + "...",
		strings.Repeat("abcd ", 20): strings.TrimSpace(strings.Repeat("abcd ", 13)) + "...",
	} {
		if got := fit(text, 71); got != want {
			t.Errorf("fit %q: %q", text, got)
		}
	}
}
