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

const startText = `Commit 3f2a91c. 100 mailboxes, 3 machines (containers on 1 host). About 35 min.

time    online accepted arrived on the way  now
`

const passProgress = startText + `14:30   67/100     2080    2047         33  machine 3 cut off (1:10 of 3:00)
27:00  100/100     2450    2450          0  -

`

const passVerdicts = `PASS     mail: 2450 of 2450 arrived once, at the right mailbox, in order
PASS     wake: 10 of 10 woken, slowest 41 s (limit 60); fyi woke 0 of 10
PASS     cut 3:00: offline in 60 s (limit 90), online in 20 s (limit 120)
PASS     stop 3:10: 10 sends failed and said so; all online in 40 s (limit 120)
PASS     waiting: 300 of 300 arrived once, in order
PASS     who: matched what was running at 4 of 4 checks
RESULT: PASS (6 pass, 0 fail, 0 not run) in 27:10. Record: /tmp/scale-3f2a91c.json
`

const failProgress = startText + `14:30   67/100     2080    2047         33  machine 3 cut off (1:10 of 3:00)

error: check failed: mail. See /tmp/scale-3f2a91c.log
`

const failVerdicts = `FAIL     mail: 2449 of 2450 arrived; 1 missing: alice.g1.n001 #7
PASS     wake: 10 of 10 woken, slowest 41 s (limit 60); fyi woke 0 of 10
PASS     cut 3:00: offline in 60 s (limit 90), online in 20 s (limit 120)
PASS     stop 3:10: 10 sends failed and said so; all online in 40 s (limit 120)
PASS     waiting: 300 of 300 arrived once, in order
PASS     who: matched what was running at 4 of 4 checks
RESULT: FAIL (5 pass, 1 fail, 0 not run) in 105:07. Record: /tmp/scale-3f2a91c.json
`

const undecidedProgress = startText + `14:00  100/100     2000    2000          0  -

error: machine 2 exited at 14:02; run stopped. See /tmp/scale-3f2a91c.log
`

const undecidedVerdicts = `PASS     mail: 2000 of 2000 arrived once, at the right mailbox, in order
NOT RUN  wake: the run did not finish this phase
NOT RUN  cut: no data
NOT RUN  stop: no data
NOT RUN  waiting: no data
NOT RUN  who: no data
RESULT: COULD NOT DECIDE (1 pass, 0 fail, 5 not run) in 14:02. Record: /tmp/scale-3f2a91c.json
`

const about = 35 * time.Minute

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

var cutRow = Progress{Elapsed: at(14, 30), Online: 67, Accepted: 2080, Arrived: 2047, OnTheWay: 33,
	Now: CutOff(3), For: at(1, 10), Of: at(3, 0)}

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
				RecordFile: "/tmp/scale-3f2a91c.json", LogFile: "/tmp/scale-3f2a91c.log", Removed: true},
			passProgress, passVerdicts},
		{"fail",
			[]Progress{cutRow},
			Summary{Lines: lines(failVerdicts), Checks: checks(5, 1, 0), Result: record.Failed, Elapsed: at(105, 7),
				RecordFile: "/tmp/scale-3f2a91c.json", LogFile: "/tmp/scale-3f2a91c.log", Removed: true},
			failProgress, failVerdicts},
		{"could not decide",
			[]Progress{{Elapsed: at(14, 0), Online: 100, Accepted: 2000, Arrived: 2000}},
			Summary{Lines: lines(undecidedVerdicts), Checks: checks(1, 0, 5), Result: record.CouldNotDecide,
				Elapsed: at(14, 2), Stopped: Stopped{"machine 2 exited", at(14, 2)}, RecordFile: "/tmp/scale-3f2a91c.json",
				LogFile: "/tmp/scale-3f2a91c.log", Removed: true},
			undecidedProgress, undecidedVerdicts},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var verdicts, progress bytes.Buffer
			s := New(&verdicts, &progress, false)
			s.Start(commit, record.Standard(), 1, about)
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

// check holds a text that is not rewritten in place to the width, not counting a path, and to no control characters.
func check(t *testing.T, text string, names ...string) {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		words := line
		for _, n := range names {
			if n != "" {
				words = strings.Replace(strings.Replace(words, " See "+n, "", 1), " Record: "+n, "", 1)
			}
		}
		room := lineWidth
		if strings.HasPrefix(line, "error: ") {
			room += wordsWidth
		}
		if width(words) > room {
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
			s.Start(commit, p, 12, about)
			for _, d := range []time.Duration{0, at(105, 7)} {
				s.Progress(Progress{Elapsed: d, Online: 500, Accepted: 99999, Arrived: 99999, OnTheWay: 99999,
					Now: text})
				s.Progress(Progress{Elapsed: d, Online: 500, Now: text, For: at(99, 59), Of: at(3, 0)})
			}
			s.Overdue(at(105, 7), []record.Send{{Mark: text, To: text}, {Mark: "m99999", To: "alice.g1.n001"}})
			for _, sum := range []Summary{
				{Result: record.CouldNotDecide, Stopped: Stopped{text, at(105, 7)}},
				{Result: record.Failed, Checks: checks(0, 6, 0)},
				{Result: record.Failed, Lines: []string{"FAIL     " + text}},
			} {
				sum.RecordFile, sum.LogFile, sum.Elapsed = name, name, at(105, 7)
				s.Final(sum)
			}
			check(t, progress.String(), name)
			// The lines of the checks are printed as they are.
			check(t, strings.ReplaceAll(verdicts.String(), "FAIL     "+text+"\n", ""), name)
		}
	}
}

func TestColumnsLineUp(t *testing.T) {
	var progress bytes.Buffer
	p := record.Standard()
	p.Endpoints = 500
	s := New(&bytes.Buffer{}, &progress, false)
	s.Start(commit, p, 1, about)
	s.Progress(Progress{Elapsed: at(105, 7), Online: 500, Accepted: 12345, Arrived: 12340, OnTheWay: 10005,
		Now: ServerStopped()})
	const want = `time    online accepted arrived on the way  now
105:07 500/500    12345   12340      10005  server stopped
`
	if !strings.HasSuffix(progress.String(), want) {
		t.Errorf("got:\n%s", progress.String())
	}
}

// calls are states of which some begin a row: plain says which when not live, live which on a live screen.
var calls = []struct {
	p           Progress
	plain, live bool
}{
	{Progress{Elapsed: at(0, 10), Online: 100}, true, true},                // the first
	{Progress{Elapsed: at(0, 20), Online: 100, Accepted: 5}, false, false}, // only counts
	{Progress{Elapsed: at(0, 30), Online: 100, Accepted: 9}, true, false},  // another half minute
	{Progress{Elapsed: at(0, 40), Online: 99}, true, false},                // another Online
	{Progress{Elapsed: at(0, 50), Online: 99, OnTheWay: 1}, false, false},
	{Progress{Elapsed: at(0, 55), Online: 99, Now: ServerStopped(), For: at(0, 1), Of: at(3, 0)}, true, true}, // Now
	{Progress{Elapsed: at(0, 59), Online: 99, Now: ServerStopped(), For: at(0, 5), Of: at(3, 0)}, false, false},
	{Progress{Elapsed: at(1, 0), Online: 98, Now: ServerStopped(), For: at(0, 6), Of: at(3, 0)}, true, false},
	{Progress{Elapsed: at(1, 10), Online: 98, Now: ServerStopped()}, false, false}, // shorter: no times
	{Progress{Elapsed: at(1, 30), Online: 98, Now: ServerStopped()}, true, false},
}

const head = "\ntime    online accepted arrived on the way  now\n"

func TestRows(t *testing.T) {
	var progress bytes.Buffer
	s := New(&bytes.Buffer{}, &progress, false)
	s.endpoints = 100
	want := head
	for _, c := range calls {
		s.Progress(c.p)
		if c.plain {
			want += s.row(c.p) + "\n"
		}
	}
	if got := progress.String(); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLive(t *testing.T) {
	var progress bytes.Buffer
	s := New(&bytes.Buffer{}, &progress, true)
	s.endpoints = 100
	want, width := head, 0
	for i, c := range calls {
		s.Progress(c.p)
		row := s.row(c.p)
		if c.live {
			if i > 0 {
				want += "\n"
			}
			width = 0
		}
		want += "\r" + row + strings.Repeat(" ", max(0, width-len(row)))
		width = len(row)
	}
	s.Final(Summary{Removed: true})
	if got := progress.String(); got != want+"\n\n" {
		t.Errorf("got  %q\nwant %q", got, want+"\n\n")
	}
}

func send(n int, to string) record.Send { return record.Send{Mark: record.Mark(n), To: to} }

func TestOverdue(t *testing.T) {
	const one, two = "alice.g1.n001", "alice.g2.n002"
	many := []record.Send{send(17, one), send(18, one)}
	for n := range 30 {
		many = append(many, send(100+n, two))
	}
	const first = "warning: 2 mails overdue at 10:00: alice.g1.n001 #17, #18\n"
	const more = "warning: 30 mails overdue at 12:00: alice.g2.n002 #100, #101, #102 and 27 more\n"
	for _, live := range []bool{false, true} {
		var progress bytes.Buffer
		s := New(&bytes.Buffer{}, &progress, live)
		s.endpoints = 100
		p := Progress{Now: MailAmong(100)}
		s.Progress(p)
		s.Overdue(at(10, 0), many[:2])
		s.Progress(p)
		s.Overdue(at(11, 0), many[:2]) // said before: nothing
		s.Overdue(at(11, 0), nil)
		s.Progress(p)
		s.Overdue(at(12, 0), many)
		row := s.row(p)
		want := head + row + "\n" + first + more
		if live {
			want = head + "\r" + row + "\n" + first + "\r" + row + "\r" + row + "\n" + more
		}
		if got := progress.String(); got != want {
			t.Errorf("live %v: got  %q\nwant %q", live, got, want)
		}
		if width(strings.TrimSuffix(more, "\n")) > lineWidth {
			t.Error("the wanted line is too wide")
		}
	}
}

func TestStepsAreNotCut(t *testing.T) {
	s := New(&bytes.Buffer{}, &bytes.Buffer{}, false)
	s.endpoints = 500
	full := Progress{Elapsed: at(105, 7), Online: 500, Accepted: 99999, Arrived: 99999, OnTheWay: 99999}
	timed := map[string]bool{CutOff(12): true, ServerStopped(): true}
	for _, words := range []string{
		Starting(500), MailAmong(500), NextWake(50), Waking(50), NextCut(12), CutOff(12), MachineBack(12), NextStop(),
		ServerStopped(), ServerBack(500), NextOff(), MailboxOff(1500), MailboxBack(1500), Checking(),
	} {
		p, want := full, words
		p.Now = words
		if timed[words] {
			p.For, p.Of = at(3, 0), at(3, 0)
			want += " (3:00 of 3:00)"
		}
		if row := s.row(p); !strings.HasSuffix(row, "  "+want) || width(row) > rowWidth {
			t.Errorf("%d columns: %q", width(row), row)
		}
	}
}

func TestLiveRowsDoNotWrap(t *testing.T) {
	var progress bytes.Buffer
	s := New(&bytes.Buffer{}, &progress, true)
	s.endpoints = 500
	for _, now := range []string{strings.Repeat("long ", 40), strings.Repeat("寬", 90), "a\r\nb\x1b"} {
		s.Progress(Progress{Elapsed: at(105, 7), Online: 500, Accepted: 99999, Arrived: 99999, OnTheWay: 99999,
			Now: now, For: at(1, 0), Of: at(3, 0)})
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
	long := "/" + strings.Repeat("r", 90)
	lines := []string{"FAIL     mail: x", "PASS     wake: y", "FAIL     cut 3:00: z"}
	missed := []record.Send{send(1, "alice.g1.n001"), send(2, "alice.g1.n001")}
	const result = "RESULT: FAIL (0 pass, 1 fail, 0 not run) in 00:00.\n"
	const undecided = "RESULT: COULD NOT DECIDE (0 pass, 0 fail, 6 not run) in 00:00."
	for _, tt := range []struct {
		name               string
		late               []record.Send
		sum                Summary
		progress, verdicts string
	}{
		{"long paths", nil,
			Summary{Checks: checks(0, 0, 6), Result: record.CouldNotDecide, RecordFile: long, LogFile: long,
				Stopped: Stopped{"machine 2 exited", at(14, 2)}},
			"\nerror: machine 2 exited at 14:02 (waking 10 idle sessions); run stopped. See " + long +
				"\nwarning: containers not removed. See " + long + "\n",
			undecided + " Record: " + long + "\n"},
		{"not removed, no log", nil, Summary{Checks: checks(0, 0, 6), Result: record.CouldNotDecide},
			"\nwarning: containers not removed.\n", undecided + "\n"},
		{"mails missing", missed,
			Summary{Lines: lines, Checks: checks(0, 1, 0), Result: record.Failed, LogFile: "/a.log", Removed: true},
			"\nerror: checks failed: mail, cut; 2 mails overdue at 10:00 (waking 10 idle sessions). See /a.log\n",
			strings.Join(lines, "\n") + "\n" + result},
		{"one check", nil,
			Summary{Lines: lines[1:], Checks: checks(0, 1, 0), Result: record.Failed, LogFile: "/a.log", Removed: true},
			"\nerror: check failed: cut. See /a.log\n", strings.Join(lines[1:], "\n") + "\n" + result},
		{"two checks, no log", nil, Summary{Lines: lines, Checks: checks(0, 1, 0), Result: record.Failed, Removed: true},
			"\nerror: checks failed: mail, cut.\n", strings.Join(lines, "\n") + "\n" + result},
		{"demo", nil,
			Summary{Checks: checks(6, 0, 0), Result: record.Passed, RecordFile: "/a.json", LogFile: "/a.log",
				Removed: true, Demo: true},
			"\n", "DEMO RESULT: PASS (6 pass, 0 fail, 0 not run) in 00:00. Nothing was tested.\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var verdicts, progress bytes.Buffer
			s := New(&verdicts, &progress, false)
			s.Progress(Progress{Now: Waking(10)})
			s.Overdue(at(10, 0), tt.late)
			progress.Reset()
			s.Final(tt.sum)
			if progress.String() != tt.progress || verdicts.String() != tt.verdicts {
				t.Errorf("got %q and %q", progress.String(), verdicts.String())
			}
		})
	}
}

func TestHeader(t *testing.T) {
	for _, tt := range []struct {
		endpoints, machines, hosts int
		about                      time.Duration
		want                       string
	}{
		{1, 1, 1, at(1, 0), "1 mailbox, 1 machine (container on 1 host). About 1 min.\n"},
		{100, 12, 1, at(34, 40), "100 mailboxes, 12 machines (containers on 1 host). About 35 min.\n"}, // 80 wide
		{1000, 12, 2, at(35, 20), "1000 mailboxes, 12 machines (containers on 2 hosts).\nAbout 35 min.\n"},
	} {
		var progress bytes.Buffer
		p := record.Standard()
		p.Endpoints, p.Machines = tt.endpoints, tt.machines
		New(&bytes.Buffer{}, &progress, false).Start(commit, p, tt.hosts, tt.about)
		if got, want := progress.String(), "Commit 3f2a91c. "+tt.want; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		check(t, progress.String())
	}
	check(t, Help)
}
