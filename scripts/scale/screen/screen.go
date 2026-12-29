// Package screen shows a scale run while it goes and its verdict at the end. Rows and errors go to one writer and the
// verdict to another, so that stdout can hold the verdict alone. No line is over 80 columns but those that name a file,
// and the error line: paths are never cut. Write errors are ignored, as for any screen output. Use a Screen from one goroutine.
package screen

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bogworks/mash/scripts/scale/record"
)

const (
	lineWidth = 80
	rowWidth  = lineWidth - 1 // a row rewritten in place must not make the terminal wrap
	// The room for a cause or a step in the error line, more than any text of steps.go needs.
	wordsWidth = 40
	rowFormat  = "%-6s %7s %8s %7s %10s  "
)

// Help says what the screen shows, for the --help of a command that uses it.
const Help = `What the screen shows:
  online      mailboxes that 'mash who' lists as online, of all
              ('mash who' is the command that shows who is online)
  accepted    mails the server took from their senders
  arrived     mails handed to their receivers
  on the way  accepted and not yet arrived
  now         what the run is doing; (1:10 of 3:00) = so far, of how long

The six checks:
  mail        every accepted mail arrived once, at the right mailbox, in order
  wake        a 'task' mail wakes an idle session, an 'fyi' mail does not
  cut         a machine loses its network and comes back
  stop        the server is stopped and started again
  waiting     mail for a mailbox that is off is there when it is back
  who         'mash who' shows what is really running

A machine is a container. The idle sessions are test programs, no AI runs.
stdout has the six checks and the result, stderr everything else.
Exit codes: 0 pass, 1 fail, 2 wrong usage, 3 cancelled, 5 could not decide.
`

// Screen writes one run.
type Screen struct {
	verdicts, progress io.Writer
	live               bool
	endpoints          int
	headed             bool

	// The row before: the half minute it began in.
	half time.Duration
	// The call before.
	online int
	now    string

	// Of a live screen: whether a row is on it and not yet ended, and how wide that is.
	open  bool
	width int

	// The marks of the mails said to be overdue; how many the first warning named, when and after which step.
	said    map[string]bool
	late    int
	lateAt  time.Duration
	lateNow string
}

// New makes a screen. live says that progress is a terminal, where a row can be rewritten.
func New(verdicts, progress io.Writer, live bool) *Screen {
	return &Screen{verdicts: verdicts, progress: progress, live: live, said: map[string]bool{}}
}

// Start says what is about to run and about how long it takes.
func (s *Screen) Start(commit string, p record.Profile, hosts int, about time.Duration) {
	s.endpoints = p.Endpoints
	containers := "containers"
	if p.Machines == 1 {
		containers = "container"
	}
	first := fmt.Sprintf("Commit %.7s. %s, %s (%s on %s).", plain(commit), count(p.Endpoints, "mailbox"),
		count(p.Machines, "machine"), containers, count(hosts, "host"))
	sep, last := " ", fmt.Sprintf("About %d min.", about.Round(time.Minute)/time.Minute)
	if width(first+sep+last) > lineWidth {
		sep = "\n"
	}
	_, _ = fmt.Fprintf(s.progress, "%s%s%s\n", first, sep, last)
}

func count(n int, what string) string {
	switch {
	case n == 1:
	case strings.HasSuffix(what, "x"):
		what += "es"
	default:
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// Progress is the state of a run at one moment.
type Progress struct {
	Elapsed                             time.Duration
	Online, Accepted, Arrived, OnTheWay int
	Now                                 string        // a few words on what the run is doing, see steps.go
	For, Of                             time.Duration // of an outage: how long so far, of how long; both 0: not shown
}

// Progress shows the state, under a header before the first row. A live screen has one row for each step: a new one
// begins with the first call, when Now changes and after Overdue, and any other call rewrites the row in place. Otherwise
// a row is written at the first call, in another half minute than the row before began in, and when Online or Now
// changes; other calls show nothing.
func (s *Screen) Progress(p Progress) {
	half := p.Elapsed / (30 * time.Second)
	begins := !s.headed || half != s.half || p.Online != s.online || p.Now != s.now
	if s.live {
		begins = !s.open || p.Now != s.now
	}
	s.online, s.now = p.Online, p.Now
	if begins {
		s.half = half
	}
	if !s.headed {
		s.headed = true
		head := fmt.Sprintf(rowFormat, "time", "online", "accepted", "arrived", "on the way")
		_, _ = fmt.Fprintf(s.progress, "\n%snow\n", head)
	}
	row := s.row(p)
	if !s.live {
		if begins {
			_, _ = fmt.Fprintln(s.progress, row)
		}
		return
	}
	if begins {
		s.EndRow()
	}
	w := width(row)
	_, _ = fmt.Fprintf(s.progress, "\r%s%s", row, strings.Repeat(" ", max(0, s.width-w)))
	s.open, s.width = true, w
}

// EndRow ends the row of a live screen, so that what is written next starts on a line of its own.
func (s *Screen) EndRow() {
	if s.open {
		_, _ = fmt.Fprintln(s.progress)
		s.open, s.width = false, 0
	}
}

// Overdue warns of accepted mails that have not arrived, before the first Progress of the next step. A mail is said once
// in a run.
func (s *Screen) Overdue(at time.Duration, late []record.Send) {
	// The mails of one mailbox go together, its address said once.
	var to []string
	marks := map[string][]string{}
	n := 0
	for _, m := range late {
		if s.said[m.Mark] {
			continue
		}
		s.said[m.Mark] = true
		if marks[m.To] == nil {
			to = append(to, m.To)
		}
		marks[m.To] = append(marks[m.To], number(m.Mark))
		n++
	}
	if n == 0 {
		return
	}
	if s.late == 0 {
		s.late, s.lateAt, s.lateNow = n, at, s.now
	}
	var items []string
	for _, address := range to {
		first := len(items)
		items = append(items, marks[address]...)
		items[first] = address + " " + items[first]
	}
	head := fmt.Sprintf("warning: %s overdue at %s: ", count(n, "mail"), clock("%02d", at))
	line := ""
	for named := len(items); named > 0; named-- {
		line = head + strings.Join(items[:named], ", ")
		if named < len(items) {
			line += fmt.Sprintf(" and %d more", len(items)-named)
		}
		if width(line) <= lineWidth {
			break
		}
	}
	s.EndRow()
	_, _ = fmt.Fprintln(s.progress, cut(line, lineWidth))
}

// number is the number at the end of a mark, as #17, or the whole mark if it ends in none.
func number(mark string) string {
	digits := mark[len(strings.TrimRight(mark, "0123456789")):]
	if n, err := strconv.Atoi(digits); err == nil {
		return "#" + strconv.Itoa(n)
	}
	return mark
}

func (s *Screen) row(p Progress) string {
	row := fmt.Sprintf(rowFormat, clock("%02d", p.Elapsed), fmt.Sprintf("%d/%d", p.Online, s.endpoints),
		fmt.Sprint(p.Accepted), fmt.Sprint(p.Arrived), fmt.Sprint(p.OnTheWay))
	now, times := p.Now, ""
	if now == "" {
		now = "-"
	} else if p.For != 0 || p.Of != 0 {
		times = fmt.Sprintf(" (%s of %s)", clock("%d", p.For), clock("%d", p.Of))
	}
	// The times are kept whole: the words give way.
	return row + cut(now, rowWidth-width(row)-width(times)) + times
}

// clock is d as minutes and seconds, the minutes in the given form.
func clock(minutes string, d time.Duration) string {
	sec := int(d / time.Second)
	return fmt.Sprintf(minutes+":%02d", sec/60, sec%60)
}

// Stopped is why and when a run stopped before its end. An empty Cause: it went to its end.
type Stopped struct {
	Cause string
	At    time.Duration
}

// Summary is how a run ended.
type Summary struct {
	Lines      []string       // the judge's six, printed as they are
	Checks     []record.Check // for the counts
	Result     record.Result
	Elapsed    time.Duration
	Stopped    Stopped
	RecordFile string // the full path; "" if none was written
	LogFile    string // the full path; "" if there is none
	Removed    bool   // the containers are gone
	Demo       bool   // nothing was tested
}

// Final shows the end of a run. The last line of the verdicts is always the result's.
func (s *Screen) Final(sum Summary) {
	s.EndRow()
	_, _ = fmt.Fprintln(s.progress)
	s.failure(sum)
	if !sum.Removed {
		see(s.progress, "warning: containers not removed.", sum.LogFile)
	}
	for _, l := range sum.Lines {
		_, _ = fmt.Fprintln(s.verdicts, l)
	}
	var pass, fail, notRun int
	for _, c := range sum.Checks {
		switch c.Status {
		case record.Pass:
			pass++
		case record.Fail:
			fail++
		default:
			notRun++
		}
	}
	result := fmt.Sprintf("RESULT: %s (%d pass, %d fail, %d not run) in %s.", sum.Result, pass, fail, notRun,
		clock("%02d", sum.Elapsed))
	switch {
	case sum.Demo:
		result = "DEMO " + result + " Nothing was tested."
	case sum.RecordFile != "":
		result += " Record: " + plain(sum.RecordFile)
	}
	_, _ = fmt.Fprintln(s.verdicts, result)
}

// failure writes the one line that says what went wrong, if something did.
func (s *Screen) failure(sum Summary) {
	line, tail := "", "."
	switch {
	case sum.Stopped.Cause != "":
		line = fmt.Sprintf("%s at %s%s", cut(sum.Stopped.Cause, wordsWidth), clock("%02d", sum.Stopped.At), inStep(s.now))
		tail = "; run stopped."
	case sum.Result == record.Failed:
		var names []string
		for _, l := range sum.Lines {
			if f := strings.Fields(l); len(f) > 1 && f[0] == string(record.Fail) {
				names = append(names, strings.TrimSuffix(f[1], ":"))
			}
		}
		if len(names) == 0 {
			return
		}
		line = "check failed: "
		if len(names) > 1 {
			line = "checks failed: "
		}
		line = cut(line+strings.Join(names, ", "), wordsWidth)
		if names[0] == "mail" && s.late > 0 {
			line += fmt.Sprintf("; %s overdue at %s%s", count(s.late, "mail"), clock("%02d", s.lateAt), inStep(s.lateNow))
		}
	default:
		return
	}
	see(s.progress, "error: "+line+tail, sum.LogFile)
}

func inStep(now string) string {
	if now == "" {
		return ""
	}
	return " (" + cut(now, wordsWidth) + ")"
}

// see writes a line that ends by pointing at the log, if there is one.
func see(w io.Writer, text, logFile string) {
	if logFile != "" {
		text += " See " + plain(logFile)
	}
	_, _ = fmt.Fprintln(w, text)
}

// plain keeps text that comes in from moving the cursor or starting a new line.
func plain(s string) string {
	return strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) {
			return ' '
		}
		return c
	}, s)
}

// columns counts two for every rune that a terminal might draw wide, as the judge does.
func columns(c rune) int {
	if c < 0x300 {
		return 1
	}
	return 2
}

func width(s string) (n int) {
	for _, c := range s {
		n += columns(c)
	}
	return n
}

// cut makes text printable and cuts it to the room there is, ending in "..." if something was taken off.
func cut(text string, room int) string {
	text = plain(text)
	if width(text) <= room {
		return text
	}
	const more = "..."
	n := 0
	for i, c := range text {
		if n += columns(c); n > room-len(more) {
			return text[:i] + more
		}
	}
	return text
}
