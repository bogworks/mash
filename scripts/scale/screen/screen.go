// Package screen shows a scale run while it goes and its verdict at the end. Rows and errors go to one writer and the
// verdict to another, so that stdout can hold the verdict alone. No line is over 80 columns unless a file name makes it
// so: names are never cut. Write errors are ignored, as for any screen output. Use a Screen from one goroutine.
package screen

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/bogworks/mash/scripts/scale/record"
)

const (
	lineWidth = 80
	rowWidth  = lineWidth - 1 // a row rewritten in place must not make the terminal wrap
	rowFormat = " %-6s %7s %8s %8s %8s  "
)

// Screen writes one run.
type Screen struct {
	verdicts, progress io.Writer
	live               bool
	endpoints          int
	headed             bool

	// Of a live screen: the row that is on it and not yet ended.
	open               bool
	broken             string
	minute, keptMinute int
	width              int
}

// New makes a screen. live says that progress is a terminal, where a row can be rewritten.
func New(verdicts, progress io.Writer, live bool) *Screen {
	return &Screen{verdicts: verdicts, progress: progress, live: live, keptMinute: -1}
}

// Start says what is about to run.
func (s *Screen) Start(commit string, p record.Profile, hosts int) {
	s.endpoints = p.Endpoints
	first := fmt.Sprintf("Commit %.7s. %d test mailboxes (no AI sessions) in %s", plain(commit), p.Endpoints,
		count(p.Machines, "container"))
	sep, on := " ", "on "+count(hosts, "host")+"."
	if width(first)+width(sep+on) > lineWidth {
		sep = "\n"
	}
	_, _ = fmt.Fprintf(s.progress, "%s%s%s\n", first, sep, on)
	_, _ = fmt.Fprintln(s.progress, `"accepted" = the server took the send. "arrived" = handed to the receiver.`)
}

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// Progress is the state of a run at one moment.
type Progress struct {
	Elapsed                            time.Duration
	Online, Accepted, Arrived, Waiting int
	Broken                             string        // "" = nothing is broken
	BrokenFor, BrokenOf                time.Duration // both 0: not shown
}

// Progress shows one row, under a header before the first.
func (s *Screen) Progress(p Progress) {
	if !s.headed {
		s.headed = true
		head := fmt.Sprintf(rowFormat, "time", "online", "accepted", "arrived", "waiting")
		_, _ = fmt.Fprintf(s.progress, "\n%sbroken now\n", head)
	}
	row := s.row(p)
	if !s.live {
		_, _ = fmt.Fprintln(s.progress, row)
		return
	}
	// The row on the screen stays if the new one says another thing is broken, or if it is the first of its minute.
	if s.open && (p.Broken != s.broken || s.minute != s.keptMinute) {
		_, _ = fmt.Fprintln(s.progress)
		s.keptMinute, s.width = s.minute, 0
	}
	w := width(row)
	_, _ = fmt.Fprintf(s.progress, "\r%s%s", row, strings.Repeat(" ", max(0, s.width-w)))
	s.open, s.broken, s.minute, s.width = true, p.Broken, int(p.Elapsed/time.Minute), w
}

func (s *Screen) row(p Progress) string {
	row := fmt.Sprintf(rowFormat, clock("%02d", p.Elapsed), fmt.Sprintf("%d/%d", p.Online, s.endpoints),
		fmt.Sprint(p.Accepted), fmt.Sprint(p.Arrived), fmt.Sprint(p.Waiting))
	broken, times := p.Broken, ""
	if broken == "" {
		broken = "-"
	} else if p.BrokenFor != 0 || p.BrokenOf != 0 {
		times = fmt.Sprintf(" (%s of %s)", clock("%d", p.BrokenFor), clock("%d", p.BrokenOf))
	}
	// The times are kept whole: the name of what is broken gives way.
	return row + cut(broken, rowWidth-width(row)-width(times)) + times
}

// clock is d as minutes and seconds, the minutes in the given form.
func clock(minutes string, d time.Duration) string {
	sec := int(d / time.Second)
	return fmt.Sprintf(minutes+":%02d", sec/60, sec%60)
}

// Summary is how a run ended.
type Summary struct {
	Lines      []string       // the judge's six, printed as they are
	Checks     []record.Check // for the counts
	Result     record.Result
	Elapsed    time.Duration
	Error      string // why a run could not decide; "" if none
	RecordFile string // "" if none was written
	LogFile    string
	Removed    bool // the containers are gone
}

// Final shows the end of a run. The last line of the verdicts is always the RESULT line.
func (s *Screen) Final(sum Summary) {
	if s.open {
		_, _ = fmt.Fprintln(s.progress)
		s.open = false
	}
	_, _ = fmt.Fprintln(s.progress)
	logFile := plain(sum.LogFile)
	if sum.Error != "" {
		const head = "error: "
		see(s.progress, head+cut(sum.Error, lineWidth-len(head)-len(".")), logFile)
	}
	for _, l := range sum.Lines {
		_, _ = fmt.Fprintln(s.verdicts, l)
	}
	switch {
	case !sum.Removed:
		see(s.verdicts, "Containers NOT removed.", logFile)
	case sum.Result == record.CouldNotDecide:
		_, _ = fmt.Fprintln(s.verdicts, "Containers removed.")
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
	if sum.RecordFile != "" {
		rec := "Record: " + plain(sum.RecordFile)
		if width(result)+width(" "+rec) <= lineWidth {
			result += " " + rec
		} else {
			_, _ = fmt.Fprintln(s.verdicts, rec)
		}
	}
	_, _ = fmt.Fprintln(s.verdicts, result)
}

// see writes text and points at the log, if there is one, on the same line when that fits.
func see(w io.Writer, text, logFile string) {
	if logFile != "" {
		if !strings.HasSuffix(text, ".") {
			text += "."
		}
		ref := "See " + logFile
		sep := " "
		if width(text)+width(sep+ref) > lineWidth {
			sep = "\n"
		}
		text += sep + ref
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
