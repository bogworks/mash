package drive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
	"github.com/bogworks/mash/scripts/scale/screen"
)

const commit = "3f2a91c000000000000000000000000000000000"

type result struct {
	code     int
	output   string // the verdicts
	progress string // the rows and the error
	log      string
	dir      string
	rec      record.Record
	took     time.Duration
}

// runFake makes one whole run on the fake mesh, on a clock that does not wait.
func runFake(t *testing.T, m *mesh, o Options, cause error, interruptAfter time.Duration) result {
	t.Helper()
	return runFakeWith(t, m, o, cause, interruptAfter, nil)
}

// runFakeWith is runFake with a last change to the options made on the run's clock, where a channel that the run waits
// on must be made.
func runFakeWith(t *testing.T, m *mesh, o Options, cause error, interruptAfter time.Duration,
	inside func(*Options)) result {
	t.Helper()
	var res result
	o.Commit, o.Profile, o.Out = commit, m.profile, t.TempDir()
	if o.Stage == nil {
		o.Stage = m.stage()
	}
	if o.Binaries == nil {
		o.Binaries = map[string]string{"mash": strings.Repeat("a", 64), "mashctl": strings.Repeat("b", 64)}
	}
	var out, errOut, log bytes.Buffer
	o.Stdout, o.Stderr = &out, &errOut
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if interruptAfter > 0 {
			timer := time.AfterFunc(interruptAfter, cancel)
			defer timer.Stop()
		}
		if inside != nil {
			inside(&o)
		}
		start := time.Now()
		res.code = Run(ctx, o, &log, cause)
		res.took = time.Since(start)
		// The fake's pokes that were still on their way end with their sessions.
		time.Sleep(time.Minute)
	})
	res.output, res.progress, res.log, res.dir = out.String(), errOut.String(), log.String(), o.Out
	// Lines that name a file are not cut, and nor is the error line.
	wide := slices.DeleteFunc(append(tooWide(&out), tooWide(&errOut)...), func(l string) bool {
		return strings.Contains(l, o.Out) || strings.HasPrefix(l, "error: ")
	})
	if len(wide) > 0 {
		t.Errorf("lines over 80 columns: %q", wide)
	}
	name, _, _ := Names(commit)
	rec, err := record.ReadFile(filepath.Join(o.Out, name))
	if err != nil {
		t.Fatalf("no record: %v\n%s", err, res.output)
	}
	res.rec = rec
	return res
}

func (r result) statuses() string {
	var s []string
	for _, c := range r.rec.Checks {
		s = append(s, string(c.Status))
	}
	return strings.Join(s, ",")
}

func lines(output, prefix string) int {
	n := 0
	for _, l := range strings.Split(output, "\n") {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func checkLines(output string) int {
	return lines(output, "PASS  ") + lines(output, "FAIL  ") + lines(output, "NOT RUN  ")
}

func TestRunPasses(t *testing.T) {
	m := newMesh(record.Standard())
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 0 || r.rec.Result != record.Passed || checkLines(r.output) != 6 {
		t.Fatalf("code %d, result %s:\n%s", r.code, r.rec.Result, r.output)
	}
	if want := []string{"silence 3", "restore", "stop", "start"}; !slices.Equal(m.kinds, want) {
		t.Errorf("faults %v, want %v", m.kinds, want)
	}
	if r.took > 45*time.Minute {
		t.Errorf("the run takes %v", r.took)
	}
	t.Logf("took %v\n%s", r.took, r.output)
	if !slices.Contains(r.rec.Measurements, record.Measurement{Name: "network cut", Value: "no traffic, interface kept"}) {
		t.Errorf("measurements %v", r.rec.Measurements)
	}
	// Every step is on the screen, in the order of a run.
	rest := r.progress
	for _, words := range []string{screen.Starting(100), screen.MailAmong(100), screen.NextWake(10), screen.Waking(10),
		screen.NextCut(3), screen.CutOff(3), screen.MachineBack(3), screen.NextStop(), screen.ServerStopped(),
		screen.ServerBack(100), screen.NextOff(), screen.MailboxOff(300), screen.MailboxBack(300), screen.Checking()} {
		_, after, found := strings.Cut(rest, words)
		if !found {
			t.Fatalf("%q is not on the screen, or out of order:\n%s", words, r.progress)
		}
		rest = after
	}
	for _, l := range strings.Split(r.progress, "\n") {
		if strings.Contains(l, screen.ServerStopped()) && (!strings.Contains(l, " 0/100 ") || !strings.Contains(l, " of 3:00)")) {
			t.Errorf("a row of the stopped server: %q", l)
		}
	}
}

// tries are the sends of a run's ledger by mark, and the marks of E2E-004 meant to be refused and to be sent after the
// server's start.
func tries(t *testing.T, r result) (sent map[string][]record.Event, refused, after []string) {
	t.Helper()
	_, _, dir := Names(commit)
	events, err := record.Read(filepath.Join(r.dir, dir, "ledger-fake-1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.New(r.rec.Profile)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Sends {
		switch {
		case s.Phase != record.E2E004:
		case s.ExpectRefused:
			refused = append(refused, s.Mark)
		case s.At > plan.StopAt:
			after = append(after, s.Mark)
		}
	}
	sent = map[string][]record.Event{}
	for _, e := range events {
		if e.Sent != nil {
			sent[e.Sent.Mark] = append(sent[e.Sent.Mark], e)
		}
	}
	return sent, refused, after
}

// The mail accepted before the stop wakes nobody, so it is still unread when the server stops, and is read after the
// start only because its receivers are prompted.
func TestRunStartsSessionsInBatches(t *testing.T) {
	m := newMesh(record.Standard())
	m.onTakes = time.Second
	r := runFake(t, m, Options{Batch: 8}, nil, 0)
	if r.code != 0 || len(m.started) != 100 {
		t.Fatalf("code %d, %d started:\n%s", r.code, len(m.started), r.output)
	}
	for i, on := range m.onAt {
		if on != i/8*8 {
			t.Fatalf("start %d with %d sessions on, want %d", i, on, i/8*8)
		}
	}
	first := map[int]bool{}
	for _, e := range m.started[:8] {
		first[e.Machine] = true
	}
	if len(first) != 3 {
		t.Errorf("the first batch is on machines %v", first)
	}
}

// The wait is for all batches together, and no batch follows one that did not come up.
func TestRunBatchNotUp(t *testing.T) {
	p, err := plan.New(record.Standard())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		stuck   string
		onTakes time.Duration
		started int
		said    string
	}{
		{"one stays down", p.SpreadOut()[8], 0, 16, "15 of 100"},
		{"slow together", "", 30 * time.Second, 80, "72 of 100"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMesh(record.Standard())
			m.stuck, m.onTakes = c.stuck, c.onTakes
			r := runFake(t, m, Options{Batch: 8}, nil, 0)
			if r.code != 5 || len(m.started) != c.started || !strings.Contains(r.log, c.said) || r.took > 7*time.Minute {
				t.Errorf("code %d, %d started, took %v:\n%s", r.code, len(m.started), r.took, r.log)
			}
		})
	}
}

func TestLimits(t *testing.T) {
	for n, want := range map[int][2]time.Duration{
		20: {5 * time.Minute, 45 * time.Minute}, 100: {5 * time.Minute, 45 * time.Minute},
		300: {15 * time.Minute, 62*time.Minute + 30*time.Second}, 500: {25 * time.Minute, 80 * time.Minute},
		1000: {50 * time.Minute, 80 * time.Minute},
	} {
		if startUp, whole := Limits(n); startUp != want[0] || whole != want[1] {
			t.Errorf("%d endpoints: %v and %v, want %v", n, startUp, whole, want)
		}
	}
}

func TestRunReadsWaitingMailAfterTheStart(t *testing.T) {
	small := record.Standard()
	small.Endpoints = 20 // each receiver waits for two
	for _, profile := range []record.Profile{record.Standard(), small} {
		r := runFake(t, newMesh(profile), Options{}, nil, 0)
		if r.code != 0 || r.rec.Checks[3].Status != record.Pass {
			t.Fatalf("%d endpoints: code %d:\n%s", profile.Endpoints, r.code, r.output)
		}
		_, _, dir := Names(commit)
		events, err := record.Read(filepath.Join(r.dir, dir, "ledger-fake-1.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		p, err := plan.New(profile)
		if err != nil {
			t.Fatal(err)
		}
		arrived := map[string]time.Time{}
		for _, e := range events {
			if e.Arrival != nil {
				arrived[e.Arrival.Mark] = e.Time
			}
		}
		start, waiting := faultAt(t, r, record.ServerStart), 0
		for _, s := range p.Sends {
			if s.Phase != record.E2E004 || s.At >= plan.StopAt {
				continue
			}
			waiting++
			if at, ok := arrived[s.Mark]; !ok || !at.After(start) {
				t.Errorf("%d endpoints: %s arrived %v, the server started %v", profile.Endpoints, s.Mark, at, start)
			}
		}
		if waiting == 0 {
			t.Error("no mail was sent before the stop")
		}
	}
}

func TestRunRetriesWhileServerComesBack(t *testing.T) {
	small := record.Standard()
	small.Endpoints = 20 // so that a sender has more than one mail to one receiver after the start
	for _, c := range []struct {
		name    string
		profile record.Profile
		back    time.Duration
		taken   bool
		unsure  bool
	}{
		{"accepted in time", record.Standard(), 100 * time.Second, true, false},
		{"unknown, then accepted", record.Standard(), 100 * time.Second, true, true},
		{"later mail held for the earlier", small, 100 * time.Second, true, false},
		// Under 120 s after the first refusal, over it after the server's start.
		{"taken too late", record.Standard(), 125 * time.Second, false, false},
		{"never", record.Standard(), 5 * time.Minute, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMesh(c.profile)
			m.back, m.unsure = c.back, c.unsure
			notTaken := record.Refused
			if c.unsure {
				notTaken = record.Unknown
			}
			r := runFake(t, m, Options{}, nil, 0)
			sent, refused, after := tries(t, r)
			if c.taken && (r.code != 0 || r.rec.Result != record.Passed) {
				t.Errorf("code %d:\n%s", r.code, r.output)
			}
			if !c.taken && (r.code != 1 || r.rec.Checks[3].Status != record.Fail) {
				t.Errorf("code %d, checks %s:\n%s", r.code, r.statuses(), r.output)
			}
			for _, mark := range refused {
				if len(sent[mark]) != 1 || sent[mark][0].Sent.Outcome != notTaken {
					t.Errorf("%s, meant to be refused: %d tries", mark, len(sent[mark]))
				}
			}
			start := faultAt(t, r, record.ServerStart)
			p, err := plan.New(c.profile)
			if err != nil {
				t.Fatal(err)
			}
			last := map[[2]string]record.Event{} // by sender and receiver, the accepted try before
			retried, held := 0, 0
			for _, s := range p.Sends {
				if !slices.Contains(after, s.Mark) {
					continue
				}
				list := sent[s.Mark]
				if len(list) == 0 {
					if c.taken {
						t.Errorf("%s was not sent", s.Mark)
					}
					continue
				}
				if before, ok := last[[2]string{s.From, s.To}]; ok {
					held++
					if before.Sent.Outcome != record.Accepted || list[0].Time.Before(before.Time) {
						t.Errorf("%s was sent before the mail ahead of it was accepted", s.Mark)
					}
				}
				for i, e := range list[1:] {
					if d := e.Time.Sub(list[i].Time); d < retryEvery || d > retryEvery+time.Second || list[i].Sent.Outcome != notTaken {
						t.Errorf("%s: try %d came %v after one %s", s.Mark, i+2, d, list[i].Sent.Outcome)
					}
				}
				for _, e := range list {
					if e.Sent.Outcome != record.Accepted && e.Sent.Error == "" {
						t.Errorf("%s: a failed try without its text", s.Mark)
					}
				}
				if len(list) > 1 {
					retried++
				}
				end := list[len(list)-1]
				last[[2]string{s.From, s.To}] = end
				span := end.Time.Sub(start)
				if (end.Sent.Outcome == record.Accepted) != c.taken || span > retryFor+time.Second || (!c.taken && span < retryFor-retryEvery) {
					t.Errorf("%s: %d tries up to %v after the start, the last %s", s.Mark, len(list), span, end.Sent.Outcome)
				}
			}
			if retried == 0 {
				t.Error("nothing was tried again")
			}
			if c.profile.Endpoints == 20 && held == 0 {
				t.Error("no mail had one ahead of it")
			}
		})
	}
}

// A send to the stopped server that is slow to be refused holds back the server's start.
func TestRunSlowRefusal(t *testing.T) {
	m := newMesh(record.Standard())
	m.slow = 40 * time.Second
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 0 || r.rec.Result != record.Passed || len(m.early) != 0 {
		t.Fatalf("code %d, unanswered at the start %v:\n%s", r.code, m.early, r.output)
	}
}

func TestOutcome(t *testing.T) {
	for _, c := range []struct {
		name string
		ok   bool
		text string
		want record.Outcome
	}{
		{"sent", true, "", record.Accepted},
		{"mash says no", false, "error: mash: send to alice.g1.n002: nats: no response", record.Refused},
		{"with a hint", false, "error: alice.g1.n001 cannot sign in\nhint: run mash doctor", record.Refused},
		{"session off", false, "the session is off", record.Refused},
		{"mash is unsure", false, "error: mash: send to alice.g1.n002 timed out; the message may or may not have " +
			"been delivered. Retry with --id k", record.Unknown},
		{"no answer in time", false, "no answer to tools/call within 1m0s", record.Unknown},
		{"serve gone", false, "mash serve exited", record.Unknown},
		{"serve's input gone", false, "write |1: broken pipe", record.Unknown},
		{"cut off", false, "context canceled", record.Unknown},
		{"empty result", false, "the send tool returned nothing", record.Unknown},
		{"nothing said", false, "", record.Unknown},
	} {
		if got := outcome(Report{What: SentMail, OK: c.ok, Error: c.text}); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// A try that is not accepted is written with what mash answered, if it did, and only an accepted mail is waited for and
// counted.
func TestReportSent(t *testing.T) {
	p, err := plan.New(record.Standard())
	if err != nil {
		t.Fatal(err)
	}
	w, err := record.OpenWriter(filepath.Join(t.TempDir(), "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	r := newRun(p, nil, screen.New(io.Discard, io.Discard, false), io.Discard, w, time.Now())
	s := p.Sends[0]
	for _, c := range []struct {
		ok   bool
		text string
		want record.Outcome
	}{
		{false, "no answer to tools/call within 1m0s", record.Unknown},
		{false, "mash serve exited", record.Unknown},
		{false, "", record.Unknown},
		{false, "the session is off", record.Refused},
		{false, "error: mash: no", record.Refused},
		{false, "error: mash: it may or may not have been delivered", record.Unknown},
		{true, "", record.Accepted},
	} {
		r.report(s.From, Report{At: time.Now(), What: SentMail, Mark: s.Mark, To: s.To,
			Hash: record.BodySHA256("x"), OK: c.ok, Error: c.text})
		a := r.events[len(r.events)-1].Sent
		said := "" // only what mash's send tool answered
		if strings.HasPrefix(c.text, "error: ") {
			said = c.text
		}
		if a.Outcome != c.want || a.Error != said {
			t.Errorf("%+v: written %+v", c, a)
		}
		if _, waited := r.accepted[s.Mark]; waited != c.ok || r.arrivedLocked([]plan.Send{s}) == c.ok {
			t.Errorf("%+v: waited for %v", c, waited)
		}
	}
}

// ledger is a run's events.
func ledger(t *testing.T, r result) []record.Event {
	t.Helper()
	_, _, dir := Names(commit)
	events, err := record.Read(filepath.Join(r.dir, dir, "ledger-fake-1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func faultAt(t *testing.T, r result, a record.Action) time.Time {
	t.Helper()
	for _, e := range ledger(t, r) {
		if e.Fault != nil && e.Fault.Action == a {
			return e.Time
		}
	}
	t.Fatalf("no %s", a)
	return time.Time{}
}

// Each mail of E2E-002 has an idle line written just before it, with the hook on.
func TestRunIdleJustBeforeEachWakeMail(t *testing.T) {
	r := runFake(t, newMesh(record.Standard()), Options{}, nil, 0)
	wake := map[string]bool{}
	idle := map[string]record.Event{}
	checked := 0
	events := ledger(t, r)
	for _, e := range events {
		if s := e.Planned; s != nil && s.Phase == record.E2E002 {
			wake[s.Mark] = true
		}
	}
	for _, e := range events {
		switch {
		case e.Idle != nil:
			idle[e.Idle.Endpoint] = e
		case e.Sent != nil && wake[e.Sent.Mark]:
			checked++
			last, ok := idle[e.Sent.To]
			if !ok || !last.Idle.HookOn || e.Time.Sub(last.Time) > time.Second {
				t.Errorf("%s: the last idle of %s was %v before, hook on %v", e.Sent.Mark, e.Sent.To,
					e.Time.Sub(last.Time), ok && last.Idle.HookOn)
			}
		}
	}
	if checked != 2*record.Standard().WakeSessions {
		t.Errorf("%d mails checked", checked)
	}
}

// whoSays is a world whose mash who lists so many as online, or fails.
type whoSays struct {
	World
	online *int
}

func (w whoSays) Who(context.Context) (map[string]record.State, error) {
	if *w.online < 0 {
		return nil, errors.New("mash who: no answer")
	}
	out := map[string]record.State{}
	for i := range *w.online {
		out[strconv.Itoa(i)] = record.Online
	}
	return out, nil
}

// The first row of a step has the number mash who gave for it, and an older answer is never shown for a new step.
func TestStepAsksWho(t *testing.T) {
	p, err := plan.New(record.Standard())
	if err != nil {
		t.Fatal(err)
	}
	w, err := record.OpenWriter(filepath.Join(t.TempDir(), "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	var rows bytes.Buffer
	scr := screen.New(io.Discard, &rows, false)
	online := 42
	r := newRun(p, whoSays{online: &online}, scr, io.Discard, w, time.Now())
	row := func(words string) string {
		for _, l := range strings.Split(rows.String(), "\n") {
			if strings.Contains(l, words) {
				return l
			}
		}
		t.Fatalf("no row of %q:\n%s", words, rows.String())
		return ""
	}
	scr.Start(commit, record.Standard(), 1, expected)
	ctx := t.Context()
	r.step(ctx, screen.NextOff())
	online = 99
	r.fault(ctx, record.Fault{Action: record.EndpointStop, Endpoint: p.Off}, time.Now())
	online = -1 // no answer: the 99 of the step before is not passed off as this one's
	r.step(ctx, screen.Checking())
	online = 7
	r.fault(ctx, record.Fault{Action: record.ServerStop}, time.Now())
	for words, want := range map[string]string{screen.NextOff(): " 42/100 ", screen.MailboxOff(300): " 99/100 ",
		screen.Checking(): " 0/100 ", screen.ServerStopped(): " 0/100 "} {
		if l := row(words); !strings.Contains(l, want) {
			t.Errorf("%q: want%sin %q", words, want, l)
		}
	}
}

func TestRunFailsOnLostMail(t *testing.T) {
	m := newMesh(record.Standard())
	m.lose = record.Mark(1)
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 1 || r.rec.Result != record.Failed || r.rec.Checks[0].Status != record.Fail || checkLines(r.output) != 6 {
		t.Fatalf("code %d, checks %s:\n%s", r.code, r.statuses(), r.output)
	}
}

// A lost mail is warned of when its step is given up, and "end" is asked after the last mail that does arrive.
func TestRunOverdueAndEnd(t *testing.T) {
	m := newMesh(record.Standard())
	m.lose = record.Mark(1)
	r := runFake(t, m, Options{}, nil, 0)
	before, after, found := strings.Cut(r.progress, "warning: 1 mail overdue at ")
	if !found || strings.Contains(before, screen.NextWake(10)) || !strings.Contains(after, screen.NextWake(10)) {
		t.Errorf("no warning before the next step:\n%s", r.progress)
	}
	var arrived, end time.Time
	for _, e := range ledger(t, r) {
		if e.Arrival != nil && e.Time.After(arrived) {
			arrived = e.Time
		}
		if e.Who != nil && e.Who.Moment == record.End {
			end = e.Time
		}
	}
	if !end.After(arrived) {
		t.Errorf("end asked at %v, last arrival at %v", end, arrived)
	}
}

func TestRunFailsOnCutNotShown(t *testing.T) {
	m := newMesh(record.Standard())
	m.cutUnlisted = true
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 1 || r.rec.Checks[2].Status != record.Fail {
		t.Fatalf("code %d, checks %s:\n%s", r.code, r.statuses(), r.output)
	}
}

func TestRunInterrupted(t *testing.T) {
	r := runFake(t, newMesh(record.Standard()), Options{}, nil, 12*time.Minute)
	if r.code != 3 || r.rec.Result != record.CouldNotDecide || checkLines(r.output) != 6 ||
		r.rec.Checks[5].Status != record.NotRun || !strings.Contains(r.progress, "error: cancelled at 12:00") {
		t.Fatalf("code %d, checks %s:\n%s", r.code, r.statuses(), r.output)
	}
}

func TestRunStandInWithoutPrompt(t *testing.T) {
	m := newMesh(record.Standard())
	m.noPrompt = true
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 5 || !strings.Contains(r.log, "no mail was sent") || !strings.Contains(r.log, "does not know a command") ||
		!strings.Contains(r.progress, "a test session lacks a command") || r.took > 10*time.Minute {
		t.Fatalf("code %d after %v:\n%s", r.code, r.took, r.output)
	}
}

func TestRunMachineDoesNotStart(t *testing.T) {
	stage := func(context.Context, string, func(context.Context, Env) error) (Outcome, error) {
		return Outcome{Removed: true}, errors.New("rig: machine 2 did not start")
	}
	r := runFake(t, newMesh(record.Standard()), Options{Stage: stage}, nil, 0)
	recordName, logName, _ := Names(commit)
	if r.code != 5 || checkLines(r.output) != 6 || lines(r.output, "NOT RUN  ") != 6 ||
		!strings.Contains(r.log, "error: no mail was sent: rig: machine 2 did not start") ||
		!strings.Contains(r.progress, "error: the machines did not start at 00:00") ||
		!strings.Contains(r.progress, "See "+filepath.Join(r.dir, logName)) ||
		!strings.Contains(r.output, "Record: "+filepath.Join(r.dir, recordName)) {
		t.Fatalf("code %d:\n%s", r.code, r.output)
	}
}

func TestRunWithoutStandIn(t *testing.T) {
	r := runFake(t, newMesh(record.Standard()), Options{Binaries: map[string]string{}},
		errors.New("there is no stand-in program (scripts/scale/standin)"), 0)
	if r.code != 5 || !strings.Contains(r.log, "there is no stand-in program") ||
		!strings.Contains(r.progress, "the programs were not built") || lines(r.output, "NOT RUN  ") != 6 {
		t.Fatalf("code %d:\n%s", r.code, r.output)
	}
}

// A secret in a file of the run keeps it from passing, and is not repeated.
func TestRunSecretIsNotAPass(t *testing.T) {
	m := newMesh(record.Standard())
	seed := "SUA" + strings.Repeat("B", 55)
	stage := func(ctx context.Context, dir string, fn func(context.Context, Env) error) (Outcome, error) {
		out, err := m.stage()(ctx, dir, fn)
		if werr := os.WriteFile(filepath.Join(dir, rig.ServerLogFile), []byte(seed+"\n"), 0o600); werr != nil {
			return out, werr
		}
		return out, err
	}
	r := runFake(t, m, Options{Stage: stage}, nil, 0)
	if r.code != 5 || r.rec.Result != record.CouldNotDecide || !strings.Contains(r.progress, "do not pass on") ||
		strings.Contains(r.output+r.progress, seed) {
		t.Fatalf("code %d:\n%s", r.code, r.output)
	}
}

// A session that ends by itself keeps the run from passing, even one that every check is content with.
func TestRunSessionEndedIsNotAPass(t *testing.T) {
	m := newMesh(record.Standard())
	m.dies = true
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 5 || r.rec.Result != record.CouldNotDecide || r.statuses() != "PASS,PASS,PASS,PASS,PASS,PASS" ||
		!strings.Contains(r.log, "a session ended by itself") || !strings.Contains(r.progress, "a test session ended") {
		t.Fatalf("code %d, checks %s:\n%s", r.code, r.statuses(), r.output)
	}
}

// A run that breaks off after its last check is made does not pass, though every check is content.
func TestRunNotCompleteIsNotAPass(t *testing.T) {
	m := newMesh(record.Standard())
	o := Options{Commit: commit, Profile: m.profile, Out: t.TempDir(), Stage: m.stage(),
		Binaries: map[string]string{"mash": strings.Repeat("a", 64)}, Stdout: io.Discard, Stderr: io.Discard}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		Run(ctx, o, onLine{string(record.E2E006) + " ran to its end", cancel}, nil)
		time.Sleep(time.Minute)
	})
	name, _, _ := Names(commit)
	rec, err := record.ReadFile(filepath.Join(o.Out, name))
	if err != nil {
		t.Fatal(err)
	}
	r := result{rec: rec}
	if rec.Result != record.CouldNotDecide || r.statuses() != "PASS,PASS,PASS,PASS,PASS,PASS" {
		t.Fatalf("result %s, checks %s", rec.Result, r.statuses())
	}
}

// While the files are scanned, the record that is staged does not say PASS: a run cut off there leaves no passing one.
func TestRunStagesNoPass(t *testing.T) {
	m := newMesh(record.Standard())
	name, _, _ := Names(commit)
	staged := make(chan record.Result, 1)
	stage := func(ctx context.Context, dir string, fn func(context.Context, Env) error) (Outcome, error) {
		out, err := m.stage()(ctx, dir, fn)
		// The server's log is scanned after the staged record: opening this pipe waits for that scan.
		pipe := filepath.Join(dir, rig.ServerLogFile)
		if ferr := syscall.Mkfifo(pipe, 0o600); ferr != nil {
			return out, errors.Join(err, ferr)
		}
		go func() {
			w, werr := os.OpenFile(pipe, os.O_WRONLY, 0)
			if werr != nil {
				t.Error(werr)
				return
			}
			rec, rerr := record.ReadFile(filepath.Join(filepath.Dir(dir), name+".unscanned"))
			if rerr != nil {
				t.Error(rerr)
			}
			staged <- rec.Result
			_ = w.Close()
		}()
		return out, err
	}
	r := runFake(t, m, Options{Stage: stage}, nil, 0)
	if got := <-staged; got != record.CouldNotDecide {
		t.Errorf("staged as %q", got)
	}
	if r.code != 0 || r.rec.Result != record.Passed {
		t.Errorf("code %d, published %q", r.code, r.rec.Result)
	}
	if _, err := os.Stat(filepath.Join(r.dir, name+".unscanned")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the staged record is left: %v", err)
	}
}

// onLine calls do when a line with words is written.
type onLine struct {
	words string
	do    func()
}

func (w onLine) Write(b []byte) (int, error) {
	if strings.Contains(string(b), w.words) {
		w.do()
	}
	return len(b), nil
}

// No record says PASS under its name when the scan found a secret: not even when nothing more can be written.
func TestRunSecretAndNoRewriteLeavesNoPass(t *testing.T) {
	m := newMesh(record.Standard())
	out := filepath.Join(t.TempDir(), "out")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	stage := func(ctx context.Context, dir string, fn func(context.Context, Env) error) (Outcome, error) {
		o, err := m.stage()(ctx, dir, fn)
		seed := []byte("SUA" + strings.Repeat("B", 55) + "\n")
		return o, errors.Join(err, os.WriteFile(filepath.Join(dir, rig.ServerLogFile), seed, 0o600))
	}
	// The directory goes away once the secret is found, so nothing more can be written there.
	moved := out + ".moved"
	log := onLine{"do not pass on", func() {
		if err := os.Rename(out, moved); err != nil {
			t.Error(err)
		}
	}}
	o := Options{Commit: commit, Profile: m.profile, Out: out, Stdout: io.Discard, Stderr: io.Discard, Stage: stage,
		Binaries: map[string]string{"mash": strings.Repeat("a", 64), "mashctl": strings.Repeat("b", 64)}}
	synctest.Test(t, func(t *testing.T) {
		if code := Run(t.Context(), o, log, nil); code != 5 {
			t.Errorf("code %d", code)
		}
		time.Sleep(time.Minute)
	})
	name, _, _ := Names(commit)
	if _, err := os.Stat(moved); err != nil {
		t.Fatalf("the secret was not found: %v", err)
	}
	rec, err := record.ReadFile(filepath.Join(moved, name))
	if !errors.Is(err, os.ErrNotExist) && (err != nil || rec.Result == record.Passed) {
		t.Errorf("a record of %q is left: %v", rec.Result, err)
	}
}

type fakeExec struct {
	mu   chan struct{}
	args []string
	got  bytes.Buffer
}

func (f *fakeExec) Exec(_ context.Context, _ int, c rig.Command) (int, error) {
	f.args = c.Args
	// An event in two writes, then everything said to the program until its input ends.
	_, _ = io.WriteString(c.Stdout, `{"at":"2026-01-02T03:04:05Z","event":"arr`)
	_, _ = io.WriteString(c.Stdout, `ived","mark":"scale-000001","from":"alice.g1.n001","via":"hook","order":1}`+"\n")
	_, err := io.Copy(&f.got, c.Stdin)
	close(f.mu)
	return 0, err
}

func TestStandInProcess(t *testing.T) {
	x := &fakeExec{mu: make(chan struct{})}
	reports := make(chan Report, 1)
	s, err := NewStandIn(x, "tls://server:4222", io.Discard).Start(t.Context(),
		record.Endpoint{Address: "alice.g1.n002", Machine: 1}, func(r Report) { reports <- r },
		func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	if r := <-reports; r.What != Arrived || r.Order != 1 || r.Via != "hook" || r.At.IsZero() {
		t.Errorf("report %+v", r)
	}
	s.On()
	s.Send("alice.g1.n003", "scalemark-000002", "Scale test mail.", record.Task)
	s.Prompt()
	s.Off()
	s.Close()
	<-x.mu
	want := `{"op":"on"}
{"id":"scalemark-000002","kind":"task","mark":"scalemark-000002","op":"send","text":"Scale test mail.","to":"alice.g1.n003"}
{"op":"prompt"}
{"op":"off"}
`
	if x.got.String() != want {
		t.Errorf("said %q", x.got.String())
	}
	if x.args[0] != rig.StandInPath || !slices.Contains(x.args, "/rig/home/.config/mash/alice.g1.n002.creds") {
		t.Errorf("ran %v", x.args)
	}
}

func TestParseWho(t *testing.T) {
	got, err := parseWho([]byte(`{"endpoints":[{"address":"alice.g1.n001","online":true},{"address":"alice.g1.n002","online":false}]}`))
	if err != nil || got["alice.g1.n001"] != record.Online || got["alice.g1.n002"] != record.Offline {
		t.Errorf("%v %v", got, err)
	}
	if _, err := parseWho([]byte(`{"error":"no"}`)); err == nil {
		t.Error("an error answer was taken for a list")
	}
}

// The script that finds the mash serve processes is run here on a process of the test's own.
func TestServingScript(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	p := exec.Command("sleep", "97.25")
	p.Env = append(os.Environ(), "MASH_ENDPOINT=alice.g1.n001")
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Process.Kill(); _ = p.Wait() }()
	out, err := exec.Command("sh", "-c", servingScript, "sh", "sleep 97.25").Output()
	if err != nil {
		t.Fatal(err)
	}
	procs := map[string]string{}
	parseServing(procs, string(out))
	if want := strconv.Itoa(p.Process.Pid) + " started "; !strings.HasPrefix(procs["alice.g1.n001"], want) {
		t.Errorf("found %v in %q", procs, out)
	}
}
