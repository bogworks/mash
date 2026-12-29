package judge

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
)

// player plays a run of the real sending plan, in which mash does everything right, into a ledger file.
type player struct {
	p       plan.Plan
	events  []record.Event
	offline map[string]bool
	procs   map[string]string
}

func (r *player) add(at time.Time, e record.Event) {
	e.Time = at
	r.events = append(r.events, e)
}

func (r *player) who(at time.Time, m record.Moment) {
	known := map[string]record.State{}
	for _, e := range r.p.Endpoints {
		known[e.Address] = record.Online
		if r.offline[e.Address] {
			known[e.Address] = record.Offline
		}
	}
	r.add(at, record.Event{Who: &record.Who{Moment: m, Listed: known, Expected: maps.Clone(known)}})
}

func (r *player) fault(at time.Time, f record.Fault) { r.add(at, record.Event{Fault: &f}) }

func (r *player) serving(at time.Time) {
	r.add(at, record.Event{Serving: &record.Serving{Processes: r.procs}})
}

// phase sends the phase's mail, each at the time the plan gives it from start on. arrives says when a mail sent at a
// time is shown to its receiver.
func (r *player) phase(ph record.Phase, start time.Time, arrives func(plan.Send, time.Time) time.Time) {
	for _, s := range r.p.Sends {
		if s.Phase != ph {
			continue
		}
		at, sum := start.Add(s.At), record.BodySHA256(plan.Body(s.Mark))
		a := record.Attempt{Mark: s.Mark, From: s.From, To: s.To, Outcome: record.Accepted, BodySHA256: sum}
		if s.ExpectRefused {
			a.Outcome, a.Error = record.Refused, "no server"
		}
		r.add(at, record.Event{Sent: &a})
		if !s.ExpectRefused {
			r.add(arrives(s, at), record.Event{Arrival: &record.Arrival{Receiver: s.To, Sender: s.From, Mark: s.Mark,
				BodySHA256: sum, Order: 1, How: record.ByHook, Kind: s.Kind}})
		}
	}
}

// play is the whole run. Every time of it comes from the plan, apart from how long mash takes for a thing.
func play(t *testing.T, profile record.Profile) []record.Event {
	t.Helper()
	p, err := plan.New(profile)
	if err != nil {
		t.Fatal(err)
	}
	r := &player{p: p, offline: map[string]bool{}, procs: map[string]string{}}
	for _, e := range p.Endpoints {
		r.procs[e.Address] = "1@" + e.Address
	}
	soon := func(_ plan.Send, at time.Time) time.Time { return at.Add(time.Second) }
	now := base
	r.who(now, record.AllUp)

	now = now.Add(time.Minute)
	r.phase(record.E2E001, now, soon)
	now = now.Add(plan.FlowFor)

	// The sessions are idle before the task; woken after the default 45 s, they read it and are idle again.
	idle := func(at time.Time, ep string) {
		r.add(at, record.Event{Idle: &record.Idle{Endpoint: ep, HookOn: true}})
	}
	for _, ep := range p.Idle {
		idle(now, ep)
	}
	now = now.Add(time.Second)
	r.phase(record.E2E002, now, func(s plan.Send, at time.Time) time.Time {
		if s.Kind == record.FYI {
			return at.Add(noWakeFor + time.Second)
		}
		r.add(at.Add(45*time.Second), record.Event{Wake: &record.Wake{Endpoint: s.To}})
		idle(at.Add(47*time.Second), s.To)
		return at.Add(46 * time.Second)
	})
	now = now.Add(5 * time.Minute)

	cut := map[string]bool{}
	for _, e := range p.Endpoints {
		cut[e.Address] = e.Machine == p.CutMachine
	}
	restored := now.Add(plan.CutFor)
	r.fault(now, record.Fault{Action: record.NetworkCut, Machine: p.CutMachine})
	r.phase(record.E2E003, now, func(s plan.Send, at time.Time) time.Time {
		if cut[s.To] {
			return restored.Add(10*time.Second + s.At/10)
		}
		return at.Add(time.Second)
	})
	r.offline = cut
	r.who(now.Add(80*time.Second), record.Poll)
	r.who(now.Add(100*time.Second), record.MachineCut)
	r.offline = map[string]bool{}
	r.fault(restored, record.Fault{Action: record.NetworkRestore, Machine: p.CutMachine})
	r.who(restored.Add(100*time.Second), record.Poll)
	now = restored.Add(3 * time.Minute)

	r.serving(now)
	stopped := now.Add(plan.StopAt)
	started := stopped.Add(plan.StopFor)
	r.phase(record.E2E004, now, func(s plan.Send, at time.Time) time.Time {
		if at.Before(stopped) {
			return started.Add(5*time.Second + s.At/10)
		}
		return at.Add(time.Second)
	})
	r.fault(stopped, record.Fault{Action: record.ServerStop})
	r.fault(started, record.Fault{Action: record.ServerStart})
	r.who(started.Add(100*time.Second), record.Poll)
	r.serving(started.Add(101 * time.Second))
	r.who(started.Add(130*time.Second), record.ServerBack)
	now = started.Add(3 * time.Minute)

	r.fault(now, record.Fault{Action: record.EndpointStop, Endpoint: p.Off})
	now = now.Add(time.Second)
	on := now.Add(plan.OffFor + time.Second)
	r.phase(record.E2E005, now, func(s plan.Send, _ time.Time) time.Time { return on.Add(time.Second + s.At/10) })
	r.fault(on, record.Fault{Action: record.EndpointStart, Endpoint: p.Off})
	r.who(on.Add(3*time.Minute), record.End)

	path := filepath.Join(t.TempDir(), "ledger")
	w, err := record.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(w); err != nil {
		t.Fatal(err)
	}
	for _, e := range renumber(r.events) {
		if err := w.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	events, err := record.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// The plan and the judge agree: a run of the real plan without a fault passes, one with a fault fails where it lies.
func TestRealPlan(t *testing.T) {
	const p, f = record.Pass, record.Fail
	expect := func(t *testing.T, events []record.Event, profile record.Profile, want ...record.Status) []record.Check {
		t.Helper()
		got := Judge(events, profile, record.Phases())
		if !slices.Equal(statuses(got.Checks), want) {
			for i, c := range got.Checks {
				t.Errorf("%s: %.400s", got.Lines[i], c.Detail)
			}
		}
		return got.Checks
	}
	standard := record.Standard()
	t.Run("perfect", func(t *testing.T) {
		events := play(t, standard)
		expect(t, events, standard, p, p, p, p, p, p)
		if l := Judge(events, standard, record.Phases()).Lines[0]; !strings.Contains(l, "2450 of 2450 arrived once") {
			t.Error(l)
		}
	})
	t.Run("perfect, 500 endpoints", func(t *testing.T) {
		big := standard
		big.Endpoints = 500
		expect(t, play(t, big), big, p, p, p, p, p, p)
	})
	t.Run("perfect, 5 machines", func(t *testing.T) {
		five := standard
		five.Machines = 5
		events := play(t, five)
		expect(t, events, five, p, p, p, p, p, p)
		// Machine 1 hears nothing from the others until the cut is over.
		on := map[string]int{}
		for _, e := range record.Endpoints(five) {
			on[e.Address] = e.Machine
		}
		cut := events[find(events, func(e record.Event) bool { return e.Fault != nil && e.Fault.Action == record.NetworkCut })]
		for i, e := range events {
			if a := e.Arrival; a != nil && on[a.Receiver] == 1 && on[a.Sender] != 1 && e.Time.After(cut.Time) && e.Time.Before(cut.Time.Add(plan.CutFor)) {
				events[i].Time = cut.Time.Add(plan.CutFor + 5*time.Second)
			}
		}
		checks := expect(t, renumber(events), five, p, p, f, p, p, p)
		if !strings.Contains(checks[2].Detail, "arrived at machine 1 during the cut") {
			t.Error(checks[2].Detail)
		}
		// Machine 1 sends nothing to the others, or is sent nothing by them, until the cut is over.
		for want, moved := range map[string]func(from, to int) bool{
			"no mail was sent from machine 1 to another": func(from, to int) bool { return from == 1 && to != 1 },
			"no mail was sent to machine 1 from another": func(from, to int) bool { return from != 1 && to == 1 },
		} {
			events := play(t, five)
			late := map[string]bool{}
			for i, e := range events {
				if e.Time.Before(cut.Time) || e.Time.After(cut.Time.Add(plan.CutFor)) {
					continue
				}
				if s := e.Sent; s != nil && moved(on[s.From], on[s.To]) {
					late[s.Mark] = true
					events[i].Time = e.Time.Add(plan.CutFor)
				} else if a := e.Arrival; a != nil && late[a.Mark] {
					events[i].Time = e.Time.Add(plan.CutFor)
				}
			}
			checks := expect(t, renumber(events), five, p, p, record.NotRun, p, p, p)
			if !strings.Contains(checks[2].Detail, want) {
				t.Error(checks[2].Detail)
			}
		}
	})
	// The first check counts the mail of all phases, so it fails too.
	t.Run("one mail lost in the cut", func(t *testing.T) {
		events := play(t, standard)
		m := markOf(events, record.E2E003, nil)
		checks := expect(t, renumber(drop(events, arrivalOf(m))), standard, f, p, f, p, p, p)
		if !strings.Contains(checks[2].Detail, "missing to ") || !strings.HasSuffix(checks[2].Detail, ": "+number(m)) {
			t.Error(checks[2].Detail)
		}
	})
	t.Run("one session woken by the fyi", func(t *testing.T) {
		events := play(t, standard)
		i := find(events, func(e record.Event) bool {
			return e.Arrival != nil && e.Arrival.Kind == record.FYI
		})
		ep := events[i].Arrival.Receiver
		events = append(events, record.Event{Time: events[i].Time.Add(-time.Minute), Wake: &record.Wake{Endpoint: ep}})
		checks := expect(t, events, standard, p, f, p, p, p, p)
		if !strings.HasPrefix(checks[1].Detail, ep+" woken by the fyi") {
			t.Error(checks[1].Detail)
		}
	})
}
