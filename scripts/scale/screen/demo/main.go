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
	f.DurationVar(&o.every, "every", 10*time.Second, "run time between rows")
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

	p := record.Standard()
	s := screen.New(stdout, stderr, live)
	s.Start(commit+strings.Repeat("0", 40-len(commit)), p, 1)
	replay(s, happened, start, end, o, sleep)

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

type broken struct {
	what  string
	since time.Time
	of    time.Duration // 0: no times are shown
}

// state is what the replay has seen so far.
type state struct {
	online   int
	sends    int
	accepted map[string]bool
	arrived  map[string]bool
	broken   []broken // the newest last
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
	case e.Sent != nil && e.Sent.Accepted:
		st.sends++
		st.accepted[e.Sent.Mark] = true
	case e.Arrival != nil && e.Arrival.Mark != "":
		st.arrived[e.Arrival.Mark] = true
	case e.Fault != nil:
		st.fault(e.Time, *e.Fault)
	}
}

func (st *state) fault(at time.Time, f record.Fault) {
	b := broken{since: at}
	on := false
	switch f.Action {
	case record.NetworkCut, record.NetworkRestore:
		b.what, b.of = fmt.Sprintf("machine %d cut off", f.Machine), outageFor
		on = f.Action == record.NetworkCut
	case record.ServerStop, record.ServerStart:
		b.what, b.of = "server stopped", outageFor
		on = f.Action == record.ServerStop
		st.online = 0 // nobody is, until the next Who says otherwise
	case record.EndpointStop, record.EndpointStart:
		b.what = f.Endpoint + " off"
		on = f.Action == record.EndpointStop
	}
	st.broken = slices.DeleteFunc(st.broken, func(old broken) bool { return old.what == b.what })
	if on {
		st.broken = append(st.broken, b)
	}
}

func (st *state) progress(start time.Time, at time.Duration) screen.Progress {
	p := screen.Progress{Elapsed: at, Online: st.online, Accepted: st.sends, Arrived: len(st.arrived)}
	for mark := range st.accepted {
		if !st.arrived[mark] {
			p.Waiting++
		}
	}
	if n := len(st.broken); n > 0 {
		b := st.broken[n-1]
		p.Broken = b.what
		if b.of > 0 {
			p.BrokenFor, p.BrokenOf = start.Add(at).Sub(b.since), b.of
		}
	}
	return p
}

// replay shows a row at every step of -every and at every fault, up to end.
func replay(s *screen.Screen, events []record.Event, start time.Time, end time.Duration, o options,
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
	st := &state{accepted: map[string]bool{}, arrived: map[string]bool{}}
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
