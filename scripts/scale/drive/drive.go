package drive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bogworks/mash/scripts/scale/judge"
	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
	"github.com/bogworks/mash/scripts/scale/screen"
)

// Env is what a stage gives the run once its machines and server are up.
type Env struct {
	World    World
	StandIn  StandIn
	RunID    string
	Machines []record.Machine
}

// Outcome is what a stage says after it has taken everything down.
type Outcome struct {
	Measurements []record.Measurement
	Removed      bool
}

// Stage brings up the server and the machines, calls fn once, and takes them down whatever fn did. dir is the run's
// own directory, which it makes.
type Stage func(ctx context.Context, dir string, fn func(context.Context, Env) error) (Outcome, error)

// Options is one run.
type Options struct {
	Commit   string // the full id
	Profile  record.Profile
	Binaries map[string]string // the sha256 of mash and mashctl
	Out      string            // the directory the record, the log and the run's directory are written to
	Stdout   io.Writer         // where the verdicts go
	Stderr   io.Writer         // where the rows and the error go
	Live     bool              // Stderr is a terminal
	Stage    Stage
	Hosts    int // how many hosts the containers are on; 0: 1
	Batch    int // how many sessions are started together, the next when those are up; 0: all
	// Lost, when not nil, is closed when the connection to the host named Second is lost: the run then stops.
	Lost   <-chan struct{}
	Second string
}

// Names are the files of a run of a commit.
func Names(commit string) (recordFile, logFile, runDir string) {
	base := fmt.Sprintf("scale-%.7s", commit)
	return base + ".json", base + ".log", base + ".run"
}

// Cancelled is the exit code of a run that was cancelled before its end.
const Cancelled = 3

// stopError is why a run stopped before its end: the few words for the screen, and the error for the log.
type stopError struct {
	cause string
	err   error
}

func (e stopError) Error() string { return e.err.Error() }
func (e stopError) Unwrap() error { return e.err }

func stoppedBy(cause string, err error) error { return stopError{cause, err} }

// StoppedBy gives err the screen's words for why the run was not made, for the cause that Run is given.
func StoppedBy(cause string, err error) error { return stoppedBy(cause, err) }

// lostGrace is how long a run that broke waits for the news of a lost connection: what it broke over may be the loss,
// noticed first.
const lostGrace = 2 * time.Second

// isLost says whether lost is closed, waiting up to d for it. A nil lost never is.
func isLost(lost <-chan struct{}, d time.Duration) bool {
	if lost == nil {
		return false
	}
	select {
	case <-lost:
		return true
	default:
	}
	select {
	case <-lost:
		return true
	case <-time.After(d):
		return false
	}
}

// whyStopped is the screen's words for a run that did not go to its end. otherwise is for an error that has none.
func whyStopped(ctx context.Context, err error, otherwise string) string {
	var s stopError
	switch {
	// Before the next case: a run ended for a cause of its own was not cancelled by anyone.
	case errors.As(context.Cause(ctx), &s):
		return s.cause
	case errors.Is(ctx.Err(), context.Canceled):
		return "cancelled"
	case ctx.Err() != nil:
		return "the run took too long"
	case errors.As(err, &s):
		return s.cause
	}
	return otherwise
}

// Run runs the test once and returns the exit code: 0 pass, 1 fail, 3 cancelled, 5 could not decide. log is the run's
// log file, already open at Names' path in Out; cause, when not nil, is why the run cannot be made at all. The record
// is written however the run ends.
func Run(ctx context.Context, o Options, log io.Writer, cause error) int {
	start := time.Now()
	if abs, err := filepath.Abs(o.Out); err == nil {
		o.Out = abs
	}
	recordName, logName, dirName := Names(o.Commit)
	recordPath, dir := filepath.Join(o.Out, recordName), filepath.Join(o.Out, dirName)
	logPath := filepath.Join(o.Out, logName)
	shown := &bytes.Buffer{}
	scr := screen.New(io.MultiWriter(o.Stdout, shown), io.MultiWriter(o.Stderr, shown), o.Live)
	scr.Start(o.Commit, o.Profile, max(o.Hosts, 1), expected)
	lostWords := "the connection to " + o.Second + " was lost"
	lostError := stoppedBy(lostWords, errors.New(lostWords))
	if o.Lost != nil {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		go func(ctx context.Context) {
			select {
			case <-o.Lost:
				cancel(lostError)
			case <-ctx.Done():
			}
		}(ctx)
	}

	var (
		events   []record.Event
		finished []record.Phase
		env      Env
		outcome  = Outcome{Removed: true}
		ledger   string
		ran      bool // the phases were begun
		complete bool // and went to their end
		stopped  screen.Stopped
		lost     bool // the connection to the second host, before the run's end
	)
	stop := func(err error, otherwise string) {
		stopped = screen.Stopped{Cause: whyStopped(ctx, err, otherwise), At: time.Since(start)}
	}
	// lostBy looks, at the end of the run, whether the connection is gone. broke is how the run ended.
	lostBy := func(broke error) {
		grace := time.Duration(0)
		if broke != nil {
			grace = lostGrace
		}
		if lost = isLost(o.Lost, grace); lost && stopped.Cause != "cancelled" {
			stopped = screen.Stopped{Cause: lostWords, At: time.Since(start)}
		}
	}
	otherwise := "the programs were not built"
	err := cause
	var p plan.Plan
	if err == nil {
		otherwise = "the run could not be planned"
		p, err = plan.New(o.Profile)
	}
	if err == nil && isLost(o.Lost, 0) { // while the programs were built
		err = lostError
	}
	if err == nil {
		otherwise = "the machines did not start"
		outcome, err = o.Stage(ctx, dir, func(ctx context.Context, e Env) (ferr error) {
			env, ran = e, true
			defer func() {
				if complete = ferr == nil; !complete {
					stop(ferr, "the run broke off")
				}
				lostBy(ferr) // before the machines are taken down: a loss after this changes nothing
			}()
			ledger = filepath.Join(dir, "ledger-"+e.RunID+".jsonl")
			w, ferr := record.OpenWriter(ledger)
			if ferr != nil {
				return stoppedBy("the ledger was not written", ferr)
			}
			defer func() { ferr = errors.Join(ferr, w.Close()) }()
			r := newRun(p, e.World, scr, log, w, start)
			r.batch = o.Batch
			defer func() {
				r.mu.Lock()
				defer r.mu.Unlock()
				events, finished = r.events, r.finished
			}()
			return r.phases(ctx, e.StandIn)
		})
	}
	if !ran {
		stop(err, otherwise)
		lostBy(err)
	}

	report := judge.Judge(events, o.Profile, finished)
	result := record.Verdict(report.Checks)
	// A run that did not go to its end may have left every check passing: it still cannot say it passed.
	if result == record.Passed && !complete {
		result = record.CouldNotDecide
	}
	// Nor can one that lost a host, whatever its checks had seen by then.
	if result == record.Passed && lost {
		result = record.CouldNotDecide
	}
	if env.RunID == "" {
		env.RunID = "not-started-" + strconv.FormatInt(start.Unix(), 10)
	}
	var sent int
	for _, e := range events {
		if e.Sent != nil {
			sent++
		}
	}
	rec := record.Record{Commit: o.Commit, Binaries: o.Binaries, RunID: env.RunID, Profile: o.Profile,
		Machines: env.Machines, Start: start, End: time.Now(), Checks: report.Checks, Result: result,
		Measurements: append([]record.Measurement{{Name: "network cut", Value: "no traffic, interface kept"}},
			append(outcome.Measurements, slowest(events)...)...)}

	// What is wrong with the run itself. The log gets all of it; the screen's lines are short.
	var warnings []string
	note := func(msg string) {
		_, _ = fmt.Fprintf(log, "error: %s\n", rig.Redact(strings.Join(strings.Fields(msg), " ")))
	}
	// PASS says every check was made on the binaries and machines the record names.
	if result == record.Passed && (len(rec.Binaries) == 0 || len(rec.Machines) != o.Profile.Machines) {
		result, rec.Result = record.CouldNotDecide, record.CouldNotDecide
		note("the binaries or the machines of this run are not known")
		warnings = append(warnings, "warning: the binaries or the machines of this run are not known.")
	}
	if lost {
		note(lostWords)
	}
	if err != nil {
		msg := err.Error()
		if sent == 0 && !strings.Contains(msg, "no mail was sent") {
			msg = "no mail was sent: " + msg
		}
		note(msg)
		if complete {
			warnings = append(warnings, "warning: the run did not end cleanly, see the log.")
		}
	}

	// Before the scan has passed no file says PASS: an interrupted run would leave it, and scripts/releasecheck takes a
	// record under any name. So the record is staged as undecided.
	unscanned := recordPath + ".unscanned"
	written := recordPath
	notWritten := func(werr error) {
		note("the record was not written: " + werr.Error())
		warnings = append(warnings, "warning: the record was not written, see the log.")
		_ = os.Remove(unscanned)
		written = ""
		if result == record.Passed {
			result = record.CouldNotDecide
		}
	}
	staged := rec
	if staged.Result == record.Passed {
		staged.Result = record.CouldNotDecide
	}
	if werr := record.WriteFile(unscanned, staged); werr != nil {
		notWritten(werr)
	}

	// REQ-008: neither the files nor the output may hold a secret.
	var files []string
	for _, f := range []string{unscanned, logPath, ledger, filepath.Join(dir, rig.ServerLogFile)} {
		if _, serr := os.Stat(f); f != "" && serr == nil {
			files = append(files, f)
		}
	}
	leaks, serr := rig.ScanFiles(files...)
	for _, k := range rig.ScanBytes(shown.Bytes()) {
		leaks = append(leaks, rig.Leak{File: "the output", Kind: k})
	}
	if serr != nil {
		note("the files could not be scanned for secrets: " + serr.Error())
		warnings = append(warnings, "warning: the files could not be scanned for secrets, see the log.")
	}
	for _, l := range leaks {
		if l.File == unscanned {
			l.File = recordPath
		}
		msg := fmt.Sprintf("do not pass on %s: it holds a secret (%s)", filepath.Base(l.File), l.Kind)
		note(msg)
		warnings = append(warnings, "warning: "+msg)
	}
	// A run whose record holds a secret, or could not be looked through, is not passed.
	if (serr != nil || len(leaks) > 0) && result == record.Passed {
		result, rec.Result = record.CouldNotDecide, record.CouldNotDecide
	}
	if written != "" {
		publish := func() error { return os.Rename(unscanned, recordPath) }
		if rec.Result == record.Passed { // the staged record does not say so
			publish = func() error {
				if werr := record.WriteFile(recordPath, rec); werr != nil {
					return werr
				}
				return os.Remove(unscanned)
			}
		}
		if werr := publish(); werr != nil {
			notWritten(werr)
		}
	}

	scr.Final(screen.Summary{Lines: report.Lines, Checks: report.Checks, Result: result, Elapsed: time.Since(start),
		Stopped: stopped, RecordFile: written, LogFile: logPath, Removed: outcome.Removed})
	for _, w := range warnings {
		_, _ = fmt.Fprintln(o.Stderr, w)
	}
	if stopped.Cause == "cancelled" {
		return Cancelled
	}
	return result.ExitCode()
}

// slowest is the longest time from the server taking a flow mail to its receiver being shown it, reported only.
func slowest(events []record.Event) []record.Measurement {
	taken := map[string]record.Attempt{}
	at := map[string]time.Time{}
	var worst time.Duration
	found := false
	for _, e := range events {
		if s := e.Sent; s != nil && s.Outcome == record.Accepted {
			taken[s.Mark], at[s.Mark] = *s, e.Time
		}
	}
	flow := map[string]bool{}
	for _, e := range events {
		if s := e.Planned; s != nil && s.Phase == record.E2E001 {
			flow[s.Mark] = true
		}
	}
	for _, e := range events {
		if a := e.Arrival; a != nil && flow[a.Mark] && a.Receiver == taken[a.Mark].To {
			flow[a.Mark] = false // the first time only
			worst, found = max(worst, e.Time.Sub(at[a.Mark])), true
		}
	}
	if !found {
		return nil
	}
	return []record.Measurement{{Name: "slowest delivery of the flow", Value: strconv.FormatFloat(worst.Seconds(), 'f', 1, 64), Unit: "s"}}
}
