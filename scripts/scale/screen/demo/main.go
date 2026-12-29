// Command demo replays a ledger of the scale test on its screen, so that the screen can be shown without a run.
// Nothing is started: all it shows comes from the ledger, and the commit and the file names it prints are made up.
//
//	go run ./scripts/scale/screen/demo [-speed N] [-every D] [-stop-at D] LEDGER [LEDGER ...]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/term"

	"github.com/bogworks/mash/scripts/scale/judge"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/screen"
)

const (
	usage     = "usage: demo [-speed N] [-every D] [-stop-at D] LEDGER [LEDGER ...]"
	commit    = "3f2a91c"
	outageFor = 3 * time.Minute // the length of a cut and of a stop
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, term.IsTerminal(int(os.Stderr.Fd())), time.Sleep))
}

type options struct {
	speed         float64
	every, stopAt time.Duration
	ledgers       []string
}

func parse(args []string) (o options, err error) {
	f := flag.NewFlagSet("demo", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Float64Var(&o.speed, "speed", 60, "run seconds in one second; 0 = do not wait")
	f.DurationVar(&o.every, "every", 10*time.Second, "run time between two updates of the screen")
	f.DurationVar(&o.stopAt, "stop-at", 0, "stop the replay here; 0 = the whole ledger")
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return o, errors.New(usage)
		}
		return o, fmt.Errorf("%w; %s", err, usage)
	}
	o.ledgers = f.Args()
	if len(o.ledgers) == 0 || !(o.speed >= 0) || o.every <= 0 || o.stopAt < 0 {
		return o, errors.New(usage)
	}
	return o, nil
}

func run(args []string, stdout, stderr io.Writer, live bool, sleep func(time.Duration)) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintln(stderr, "error: "+oneLine(err.Error()))
		return 2
	}
	o, err := parse(args)
	if err != nil {
		return fail(err)
	}
	all, err := record.Read(o.ledgers...)
	if err != nil {
		return fail(err)
	}
	what := oneLine(filepath.Base(o.ledgers[0]))
	if n := len(o.ledgers); n > 1 {
		what = fmt.Sprintf("%d ledgers", n)
	}
	_, _ = fmt.Fprintf(stderr, "Demo: replaying %s. Nothing is running.\n", what)

	// The plan is there before the start; the replay begins with the first thing that happened.
	var planned, happened []record.Event
	for _, e := range all {
		if e.Planned != nil {
			planned = append(planned, e)
		} else {
			happened = append(happened, e)
		}
	}
	var start time.Time
	var end time.Duration
	if len(happened) > 0 {
		start = happened[0].Time
		end = happened[len(happened)-1].Time.Sub(start)
	}
	p := record.Standard()
	st := newState(p, planned, happened) // of the whole ledger, also with -stop-at
	stopped := o.stopAt > 0
	finished := record.Phases()
	if stopped {
		end = min(end, o.stopAt)
		n := 0
		for n < len(happened) && happened[n].Time.Sub(start) <= o.stopAt {
			n++
		}
		finished = finishedBy(planned, happened, start.Add(o.stopAt))
		happened = happened[:n]
	}

	s := screen.New(stdout, stderr, live)
	s.Start(commit+strings.Repeat("0", 40-len(commit)), p, 1)
	replay(s, st, happened, start, end, o, sleep)

	report := judge.Judge(slices.Concat(planned, happened), p, finished)
	sum := screen.Summary{
		Lines: report.Lines, Checks: report.Checks, Result: record.Verdict(report.Checks), Elapsed: end,
		RecordFile: "scale-" + commit + ".json", LogFile: "scale-" + commit + ".log", Removed: true,
	}
	if stopped {
		sec := int(end / time.Second)
		sum.Error = fmt.Sprintf("stopped at %02d:%02d", sec/60, sec%60)
		sum.RecordFile = ""
		if sum.Result == record.Passed {
			sum.Result = record.CouldNotDecide
		}
	}
	s.Final(sum)
	return sum.Result.ExitCode()
}

// oneLine keeps a name or an error on one line.
func oneLine(s string) string {
	return strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) {
			return ' '
		}
		return c
	}, s)
}

// finishedBy is the mail phases that were through at the stop: every accepted mail of the phase that the whole ledger
// has arrived by then, and a send of a later phase was tried by then. E2E-006 is never through before the end.
func finishedBy(planned, happened []record.Event, stop time.Time) []record.Phase {
	phaseOf := map[string]record.Phase{}
	for _, e := range planned {
		phaseOf[e.Planned.Mark] = e.Planned.Phase
	}
	arrived := map[string]bool{}
	for _, e := range happened {
		if e.Arrival != nil && !e.Time.After(stop) {
			arrived[e.Arrival.Mark] = true
		}
	}
	phases := record.Phases()
	waiting := map[record.Phase]bool{}
	latest := -1 // the last phase that has begun
	for _, e := range happened {
		if e.Sent == nil {
			continue
		}
		ph, ok := phaseOf[e.Sent.Mark]
		if !ok {
			continue
		}
		if !e.Time.After(stop) {
			latest = max(latest, slices.Index(phases, ph))
		}
		if e.Sent.Accepted && !arrived[e.Sent.Mark] {
			waiting[ph] = true
		}
	}
	var out []record.Phase
	for i, ph := range phases {
		if i < latest && !waiting[ph] {
			out = append(out, ph)
		}
	}
	return out
}

// step is where a run is. The demo follows it from the events; it never goes back.
type step int

const (
	mailAmong step = iota
	nextWake
	waking
	nextCut
	cutOff
	machineBack
	nextStop
	serverStopped
	serverBack
	nextOff
	mailboxOff
	mailboxBack
	checking
)

// state is what the replay has seen so far.
type state struct {
	p        record.Profile
	phaseOf  map[string]record.Phase // by mark, from the plan
	due      map[string]bool         // marks that the whole ledger accepts and shows arriving, and that have not yet
	online   int
	up       bool // all are online, by a Who since the last restore or server start
	sends    int
	accepted map[string]bool
	arrived  map[string]bool
	step     step
	machine  int       // of the cut
	since    time.Time // of the cut or the server stop
}

func newState(p record.Profile, planned, happened []record.Event) *state {
	st := &state{p: p, phaseOf: map[string]record.Phase{}, due: map[string]bool{}, accepted: map[string]bool{},
		arrived: map[string]bool{}}
	for _, e := range planned {
		st.phaseOf[e.Planned.Mark] = e.Planned.Phase
	}
	arrives := map[string]bool{}
	for _, e := range happened {
		if e.Arrival != nil {
			arrives[e.Arrival.Mark] = true
		}
	}
	for _, e := range happened {
		if e.Sent != nil && e.Sent.Accepted && arrives[e.Sent.Mark] {
			st.due[e.Sent.Mark] = true
		}
	}
	return st
}

// to moves to a later step, and says whether it did.
func (st *state) to(s step) bool {
	if s <= st.step {
		return false
	}
	st.step = s
	return true
}

func (st *state) take(e record.Event) {
	switch {
	case e.Who != nil:
		st.online = 0
		for _, s := range e.Who.Listed {
			if s == record.Online {
				st.online++
			}
		}
		st.up = st.online == st.p.Endpoints
	case e.Sent != nil:
		if st.phaseOf[e.Sent.Mark] == record.E2E002 {
			st.to(waking)
		}
		if e.Sent.Accepted {
			st.sends++
			st.accepted[e.Sent.Mark] = true
		}
	case e.Arrival != nil && e.Arrival.Mark != "":
		st.arrived[e.Arrival.Mark] = true
		delete(st.due, e.Arrival.Mark)
	case e.Idle != nil:
		st.to(waking)
	case e.Fault != nil:
		st.fault(e.Time, *e.Fault)
	}
	st.settle()
}

func (st *state) fault(at time.Time, f record.Fault) {
	switch f.Action {
	case record.NetworkCut:
		if st.to(cutOff) {
			st.machine, st.since = f.Machine, at
		}
	case record.NetworkRestore:
		if st.to(machineBack) {
			st.machine, st.up = f.Machine, false
		}
	case record.ServerStop:
		st.online, st.up = 0, false // nobody is, until the next Who says otherwise
		if st.to(serverStopped) {
			st.since = at
		}
	case record.ServerStart:
		if st.to(serverBack) {
			st.up = false
		}
	case record.EndpointStop:
		st.to(mailboxOff)
	case record.EndpointStart:
		st.to(mailboxBack)
	}
}

// settle moves on from a step that ends when mail has arrived and mailboxes are online.
func (st *state) settle() {
	switch {
	case st.step == mailAmong && !st.waitsFor(record.E2E001):
		st.step = nextWake
	case st.step == waking && !st.waitsFor(record.E2E002):
		st.step = nextCut
	case st.step == machineBack && st.up && !st.waitsFor(record.E2E003):
		st.step = nextStop
	case st.step == serverBack && st.up && !st.waitsForAccepted():
		st.step = nextOff
	case st.step == mailboxBack && !st.waitsFor(record.E2E005):
		st.step = checking
	}
}

// waitsFor says that a mail of the phase is still to arrive. A mail that never does is not waited for.
func (st *state) waitsFor(ph record.Phase) bool {
	for mark := range st.due {
		if st.phaseOf[mark] == ph {
			return true
		}
	}
	return false
}

// waitsForAccepted is waitsFor of the mails that have been accepted by now, of any phase.
func (st *state) waitsForAccepted() bool {
	for mark := range st.due {
		if st.accepted[mark] {
			return true
		}
	}
	return false
}

// words is what the screen says of the step.
func (st *state) words() string {
	switch st.step {
	case mailAmong:
		return screen.MailAmong(st.p.Endpoints)
	case nextWake:
		return screen.NextWake(st.p.WakeSessions)
	case waking:
		return screen.Waking(st.p.WakeSessions)
	case nextCut:
		return screen.NextCut(st.p.Machines) // the last machine is the one that is cut
	case cutOff:
		return screen.CutOff(st.machine)
	case machineBack:
		return screen.MachineBack(st.machine)
	case nextStop:
		return screen.NextStop()
	case serverStopped:
		return screen.ServerStopped()
	case serverBack:
		return screen.ServerBack(st.p.Endpoints)
	case nextOff:
		return screen.NextOff()
	case mailboxOff:
		return screen.MailboxOff(st.p.WaitingMails)
	case mailboxBack:
		return screen.MailboxBack(st.p.WaitingMails)
	}
	return screen.Checking()
}

func (st *state) progress(start time.Time, at time.Duration) screen.Progress {
	p := screen.Progress{Elapsed: at, Online: st.online, Accepted: st.sends, Arrived: len(st.arrived), Now: st.words()}
	for mark := range st.accepted {
		if !st.arrived[mark] {
			p.Waiting++
		}
	}
	if st.step == cutOff || st.step == serverStopped {
		p.For, p.Of = start.Add(at).Sub(st.since), outageFor
	}
	return p
}

// replay updates the screen at every step of -every and at every fault, up to end.
func replay(s *screen.Screen, st *state, events []record.Event, start time.Time, end time.Duration, o options,
	sleep func(time.Duration)) {
	var rows []time.Duration
	for at := o.every; at > 0 && at <= end; at += o.every {
		rows = append(rows, at)
	}
	for _, e := range events {
		if e.Fault != nil {
			rows = append(rows, e.Time.Sub(start))
		}
	}
	slices.Sort(rows)
	var last time.Duration
	for _, at := range slices.Compact(rows) {
		for len(events) > 0 && events[0].Time.Sub(start) <= at {
			st.take(events[0])
			events = events[1:]
		}
		if o.speed > 0 {
			sleep(time.Duration(float64(at-last) / o.speed))
		}
		last = at
		s.Progress(st.progress(start, at))
	}
}
