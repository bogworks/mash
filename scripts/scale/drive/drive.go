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
	Commit    string // the full id
	Profile   record.Profile
	Binaries  map[string]string // the sha256 of mash and mashctl
	Out       string            // the directory the record, the log and the run's directory are written to
	Stdout    io.Writer         // where the screen is
	NewScreen func(io.Writer) Screen
	Stage     Stage
}

// Names are the files of a run of a commit.
func Names(commit string) (recordFile, logFile, runDir string) {
	base := fmt.Sprintf("scale-%.7s", commit)
	return base + ".json", base + ".log", base + ".run"
}

// Run runs the test once and returns the exit code: 0 PASS, 1 FAIL, 4 COULD NOT DECIDE. log is the run's log file,
// already open at Names' path; cause, when not nil, is why the run cannot be made at all.
func Run(ctx context.Context, o Options, log io.Writer, cause error) int {
	start := time.Now()
	recordName, logName, dirName := Names(o.Commit)
	recordPath, dir := filepath.Join(o.Out, recordName), filepath.Join(o.Out, dirName)
	shown := &bytes.Buffer{}
	stdout := io.MultiWriter(o.Stdout, shown)
	screen := o.NewScreen(stdout)
	screen.Start(o.Commit, o.Profile)

	var (
		events   []record.Event
		finished []record.Phase
		env      Env
		outcome  = Outcome{Removed: true}
		ledger   string
	)
	err := cause
	var p plan.Plan
	if err == nil {
		p, err = plan.New(o.Profile)
	}
	if err == nil {
		outcome, err = o.Stage(ctx, dir, func(ctx context.Context, e Env) (ferr error) {
			env = e
			ledger = filepath.Join(dir, "ledger-"+e.RunID+".jsonl")
			w, ferr := record.OpenWriter(ledger)
			if ferr != nil {
				return ferr
			}
			defer func() { ferr = errors.Join(ferr, w.Close()) }()
			r := newRun(p, e.World, screen, log, w, start)
			defer func() {
				r.mu.Lock()
				defer r.mu.Unlock()
				events, finished = r.events, r.finished
			}()
			return r.phases(ctx, e.StandIn)
		})
	}

	report := judge.Judge(events, o.Profile, finished)
	result := record.Verdict(report.Checks)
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
		Measurements: append([]record.Measurement{{Name: "network cut", Value: "interface removed"}},
			append(outcome.Measurements, slowest(events)...)...)}
	// PASS says every check was made on the binaries and machines the record names.
	if result == record.Passed && (len(rec.Binaries) == 0 || len(rec.Machines) != o.Profile.Machines) {
		result, rec.Result = record.CouldNotDecide, record.CouldNotDecide
		err = errors.Join(err, errors.New("the binaries or the machines of this run are not known"))
	}

	complain := func(msg string) {
		_, _ = fmt.Fprintln(stdout, clip("error: "+rig.Redact(msg)))
		_, _ = fmt.Fprintf(stdout, "See %s\n", logName)
		_, _ = fmt.Fprintf(log, "error: %s\n", rig.Redact(msg))
	}
	if err != nil {
		msg := strings.Join(strings.Fields(err.Error()), " ")
		if sent == 0 {
			_, _ = fmt.Fprintln(stdout, "No mail was sent.")
		}
		complain(msg)
	}

	written := recordName
	if werr := record.WriteFile(recordPath, rec); werr != nil {
		complain("the record was not written: " + werr.Error())
		written = ""
		if result == record.Passed {
			result = record.CouldNotDecide
		}
	}

	// REQ-008: neither the files nor the output may hold a secret.
	var files []string
	for _, f := range []string{recordPath, filepath.Join(o.Out, logName), ledger, filepath.Join(dir, rig.ServerLogFile)} {
		if _, serr := os.Stat(f); f != "" && serr == nil {
			files = append(files, f)
		}
	}
	leaks, serr := rig.ScanFiles(files...)
	for _, k := range rig.ScanBytes(shown.Bytes()) {
		leaks = append(leaks, rig.Leak{File: "the output", Kind: k})
	}
	switch {
	case serr != nil:
		complain("the files could not be scanned for secrets: " + serr.Error())
	case len(leaks) > 0:
		for _, l := range leaks {
			complain(fmt.Sprintf("a secret (%s) is in %s: do not pass it on", l.Kind, filepath.Base(l.File)))
		}
	}
	// A run whose record holds a secret, or could not be looked through, is not passed.
	if (serr != nil || len(leaks) > 0) && result == record.Passed {
		result, rec.Result = record.CouldNotDecide, record.CouldNotDecide
		if written != "" {
			if werr := record.WriteFile(recordPath, rec); werr != nil {
				complain("the record was not written: " + werr.Error())
			}
		}
	}

	screen.Final(Summary{Lines: report.Lines, Checks: report.Checks, Result: result, Elapsed: time.Since(start),
		RecordFile: written, Removed: outcome.Removed})
	return result.ExitCode()
}

// slowest is the longest time from the server taking a flow mail to its receiver being shown it, reported only.
func slowest(events []record.Event) []record.Measurement {
	taken := map[string]record.Attempt{}
	at := map[string]time.Time{}
	var worst time.Duration
	found := false
	for _, e := range events {
		if s := e.Sent; s != nil && s.Accepted {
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
