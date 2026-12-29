package screen

import (
	"bytes"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/bogworks/mash/scripts/scale/record"
)

const commit = "3f2a91c000000000000000000000000000000000"

const startText = `Commit 3f2a91c. 100 test mailboxes (no AI sessions) in 3 containers on 1 host.
"accepted" = the server took the send. "arrived" = handed to the receiver.

 time    online accepted  arrived  waiting  broken now
`

const passProgress = startText + ` 14:30   67/100     2080     2047       33  machine 3 cut off (1:10 of 3:00)
 27:00  100/100     2450     2450        0  -

`

const passVerdicts = `PASS     mail: 2450 of 2450 arrived once, at the right session, in order
PASS     wake: 10 of 10 idle woken (limit 60 s); 0 of 10 woken by fyi
PASS     cut 3:00: offline in 60 s (limit 90), online in 20 s (limit 120)
PASS     stop 3:10: sends refused; 100/100 online in 40 s (limit 120)
PASS     waiting: 300 of 300 arrived once, in order
PASS     who: matched what was running at 4 of 4 checks
RESULT: PASS (6 pass, 0 fail, 0 not run) in 27:10. Record: scale-3f2a91c.json
`

const failProgress = startText + ` 14:30   67/100     2080     2047       33  machine 3 cut off (1:10 of 3:00)

`

const failVerdicts = `FAIL     mail: 2449 of 2450 arrived; 1 missing: alice.g1.n001 #7
PASS     wake: 10 of 10 idle woken (limit 60 s); 0 of 10 woken by fyi
PASS     cut 3:00: offline in 60 s (limit 90), online in 20 s (limit 120)
PASS     stop 3:10: sends refused; 100/100 online in 40 s (limit 120)
PASS     waiting: 300 of 300 arrived once, in order
PASS     who: matched what was running at 4 of 4 checks
RESULT: FAIL (5 pass, 1 fail, 0 not run) in 105:07. Record: scale-3f2a91c.json
`

const undecidedProgress = startText + ` 14:00  100/100     2000     2000        0  -

error: machine 2 exited at 14:02. See scale-3f2a91c.log
`

const undecidedVerdicts = `PASS     mail: 2000 of 2000 arrived once, at the right session, in order
NOT RUN  wake: the run did not finish this phase
NOT RUN  cut: no data
NOT RUN  stop: no data
NOT RUN  waiting: no data
NOT RUN  who: no data
Containers removed.
RESULT: COULD NOT DECIDE (1 pass, 0 fail, 5 not run) in 14:02.
`

func checks(pass, fail, notRun int) []record.Check {
	var out []record.Check
	for _, s := range []struct {
		n      int
		status record.Status
	}{{pass, record.Pass}, {fail, record.Fail}, {notRun, record.NotRun}} {
		for range s.n {
			out = append(out, record.Check{Status: s.status})
		}
	}
	return out
}

// lines takes the six lines of a verdict text.
func lines(verdicts string) []string { return strings.Split(verdicts, "\n")[:6] }

func at(minutes, seconds int) time.Duration {
	return time.Duration(minutes)*time.Minute + time.Duration(seconds)*time.Second
}

var cutRow = Progress{Elapsed: at(14, 30), Online: 67, Accepted: 2080, Arrived: 2047, Waiting: 33,
	Broken: "machine 3 cut off", BrokenFor: at(1, 10), BrokenOf: at(3, 0)}

func TestWholeRuns(t *testing.T) {
	for _, tt := range []struct {
		name               string
		rows               []Progress
		sum                Summary
		progress, verdicts string
	}{
		{"pass",
			[]Progress{cutRow, {Elapsed: at(27, 0), Online: 100, Accepted: 2450, Arrived: 2450}},
			Summary{Lines: lines(passVerdicts), Checks: checks(6, 0, 0), Result: record.Passed, Elapsed: at(27, 10),
				RecordFile: "scale-3f2a91c.json", LogFile: "scale-3f2a91c.log", Removed: true},
			passProgress, passVerdicts},
		{"fail",
			[]Progress{cutRow},
			Summary{Lines: lines(failVerdicts), Checks: checks(5, 1, 0), Result: record.Failed, Elapsed: at(105, 7),
				RecordFile: "scale-3f2a91c.json", LogFile: "scale-3f2a91c.log", Removed: true},
			failProgress, failVerdicts},
		{"could not decide",
			[]Progress{{Elapsed: at(14, 0), Online: 100, Accepted: 2000, Arrived: 2000}},
			Summary{Lines: lines(undecidedVerdicts), Checks: checks(1, 0, 5), Result: record.CouldNotDecide,
				Elapsed: at(14, 2), Error: "machine 2 exited at 14:02", LogFile: "scale-3f2a91c.log", Removed: true},
			undecidedProgress, undecidedVerdicts},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var verdicts, progress bytes.Buffer
			s := New(&verdicts, &progress, false)
			s.Start(commit, record.Standard(), 1)
			for _, r := range tt.rows {
				s.Progress(r)
			}
			s.Final(tt.sum)
			if got := progress.String(); got != tt.progress {
				t.Errorf("progress:\n%s\nwant:\n%s", got, tt.progress)
			}
			if got := verdicts.String(); got != tt.verdicts {
				t.Errorf("verdicts:\n%s\nwant:\n%s", got, tt.verdicts)
			}
		})
	}
}

// check holds a text that is not rewritten in place to the width and to no control characters.
func check(t *testing.T, text string, names ...string) {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		named := false
		for _, n := range names {
			named = named || (len(n) > 40 && strings.Contains(line, n))
		}
		if width(line) > lineWidth && !named {
			t.Errorf("%d columns: %q", width(line), line)
		}
		for _, c := range line {
			if !unicode.IsPrint(c) {
				t.Errorf("control character %q in %q", c, line)
			}
		}
	}
}

func TestWidthAndControls(t *testing.T) {
	p := record.Standard()
	p.Endpoints, p.Machines = 500, 12
	texts := []string{"", "x", strings.Repeat("long ", 40), strings.Repeat("寬", 90), "a\r\nb\x1b[2Jc\td\u2028e",
		strings.Repeat("é€", 50), "bad \xff byte"}
	for n := range 100 {
		texts = append(texts, strings.Repeat("y", n), "ends."+strings.Repeat("z", n)+".")
	}
	longName := strings.Repeat("n", 90) + ".log"
	for _, text := range texts {
		for _, name := range []string{"", "scale-3f2a91c.log", longName} {
			var verdicts, progress bytes.Buffer
			s := New(&verdicts, &progress, false)
			s.Start(commit, p, 12)
			for _, d := range []time.Duration{0, at(105, 7)} {
				s.Progress(Progress{Elapsed: d, Online: 500, Accepted: 99999, Arrived: 99999, Waiting: 99999,
					Broken: text})
				s.Progress(Progress{Elapsed: d, Online: 500, Broken: text, BrokenFor: at(99, 59), BrokenOf: at(3, 0)})
			}
			s.Final(Summary{Checks: checks(6, 0, 0), Result: record.CouldNotDecide, Elapsed: at(105, 7), Error: text,
				RecordFile: name, LogFile: name})
			check(t, progress.String(), name)
			check(t, verdicts.String(), name)
		}
	}
}

func TestColumnsLineUp(t *testing.T) {
	var progress bytes.Buffer
	p := record.Standard()
	p.Endpoints = 500
	s := New(&bytes.Buffer{}, &progress, false)
	s.Start(commit, p, 1)
	s.Progress(Progress{Elapsed: at(105, 7), Online: 500, Accepted: 12345, Arrived: 12340, Waiting: 10005,
		Broken: "server stopped"})
	const want = ` time    online accepted  arrived  waiting  broken now
 105:07 500/500    12345    12340    10005  server stopped
`
	if !strings.HasSuffix(progress.String(), want) {
		t.Errorf("got:\n%s", progress.String())
	}
}

func TestLive(t *testing.T) {
	var progress bytes.Buffer
	s := New(&bytes.Buffer{}, &progress, true)
	s.Start(commit, record.Standard(), 1)
	progress.Reset()
	row := func(d time.Duration, broken string) string {
		p := Progress{Elapsed: d, Online: 100, Broken: broken}
		s.Progress(p)
		return s.row(p)
	}
	head := "\n time    online accepted  arrived  waiting  broken now\n"
	a := row(at(0, 10), "")               // the first row of minute 0
	b := row(at(0, 20), "")               // keeps a, the first of its minute
	c := row(at(0, 30), "")               // rewrites b
	d := row(at(0, 40), "server stopped") // keeps c: another thing is broken
	e := row(at(0, 50), "server stopped") // keeps d, which is kept by nothing else: it is in minute 0 as c is
	f := row(at(1, 0), "x")               // shorter: covers e; keeps nothing, e is in minute 0
	g := row(at(1, 10), "x")              // keeps f, the first of minute 1
	s.Final(Summary{})
	pad := func(longer, shorter string) string { return strings.Repeat(" ", max(0, len(longer)-len(shorter))) }
	// e: d is rewritten, since it is in minute 0 like the last kept row. f: e stays, as another thing is broken.
	want := head + "\r" + a + "\n\r" + b + "\r" + c + "\n\r" + d + "\r" + e + pad(d, e) + "\n\r" + f + "\n\r" + g +
		"\n\n"
	if got := progress.String(); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestLiveCoversALongerRow(t *testing.T) {
	var progress bytes.Buffer
	s := New(&bytes.Buffer{}, &progress, true)
	s.endpoints, s.headed = 100, true
	long := Progress{Elapsed: at(0, 10), Broken: "server stopped", BrokenFor: at(2, 0), BrokenOf: at(3, 0)}
	short := long
	short.BrokenFor, short.BrokenOf = 0, 0
	s.keptMinute = 0 // the minute has its kept row
	s.Progress(long)
	s.Progress(short)
	s.Progress(short)
	l, h := s.row(long), s.row(short)
	if want := "\r" + l + "\r" + h + strings.Repeat(" ", len(l)-len(h)) + "\r" + h; progress.String() != want {
		t.Errorf("got  %q\nwant %q", progress.String(), want)
	}
}

func TestLiveRowsDoNotWrap(t *testing.T) {
	var progress bytes.Buffer
	s := New(&bytes.Buffer{}, &progress, true)
	s.endpoints = 500
	for _, broken := range []string{strings.Repeat("long ", 40), strings.Repeat("寬", 90), "a\r\nb\x1b"} {
		s.Progress(Progress{Elapsed: at(105, 7), Online: 500, Accepted: 99999, Arrived: 99999, Waiting: 99999,
			Broken: broken, BrokenFor: at(1, 0), BrokenOf: at(3, 0)})
	}
	for line := range strings.SplitSeq(progress.String(), "\n") {
		for row := range strings.SplitSeq(line, "\r") {
			if width(row) > rowWidth {
				t.Errorf("%d columns: %q", width(row), row)
			}
			if strings.ContainsFunc(row, func(c rune) bool { return !unicode.IsPrint(c) }) {
				t.Errorf("control character in %q", row)
			}
		}
	}
}

func TestEndings(t *testing.T) {
	long := strings.Repeat("r", 60) + ".json"
	for _, tt := range []struct {
		name               string
		sum                Summary
		progress, verdicts string
	}{
		{"long record name", Summary{Checks: checks(6, 0, 0), Result: record.Passed, RecordFile: long, Removed: true},
			"\n", "Record: " + long + "\nRESULT: PASS (6 pass, 0 fail, 0 not run) in 00:00.\n"},
		{"not removed", Summary{Checks: checks(0, 0, 6), Result: record.CouldNotDecide, LogFile: "a.log"},
			"\n", "Containers NOT removed. See a.log\nRESULT: COULD NOT DECIDE (0 pass, 0 fail, 6 not run) in 00:00.\n"},
		{"not removed, no log", Summary{Checks: checks(5, 1, 0), Result: record.Failed},
			"\n", "Containers NOT removed.\nRESULT: FAIL (5 pass, 1 fail, 0 not run) in 00:00.\n"},
		{"long error", Summary{Result: record.CouldNotDecide, Error: strings.Repeat("e", 100), LogFile: "a.log",
			Removed: true},
			"\nerror: " + strings.Repeat("e", 69) + "...\nSee a.log\n",
			"Containers removed.\nRESULT: COULD NOT DECIDE (0 pass, 0 fail, 0 not run) in 00:00.\n"},
		{"error, no log", Summary{Result: record.Failed, Error: "stopped", Removed: true},
			"\nerror: stopped\n", "RESULT: FAIL (0 pass, 0 fail, 0 not run) in 00:00.\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var verdicts, progress bytes.Buffer
			New(&verdicts, &progress, false).Final(tt.sum)
			if progress.String() != tt.progress || verdicts.String() != tt.verdicts {
				t.Errorf("got %q and %q", progress.String(), verdicts.String())
			}
		})
	}
}
