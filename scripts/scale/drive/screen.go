// Package drive runs the scale test: it brings the sessions up, makes the faults, issues the planned sends, asks
// `mash who`, keeps the ledger, has the ledger judged and writes the record.
package drive

import (
	"fmt"
	"io"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// The screen belongs to package scripts/scale/screen. Screen, Progress and Summary here are its shape, and TextScreen
// is a minimal stand-in until it is there: the two types then become aliases of its types and main passes its New.

// Progress is one row of the screen.
type Progress struct {
	Elapsed                            time.Duration
	Online, Accepted, Arrived, Waiting int
	Broken                             string // "" = nothing
}

// Summary is what the run ends with.
type Summary struct {
	Lines      []string
	Checks     []record.Check
	Result     record.Result
	Elapsed    time.Duration
	RecordFile string
	Removed    bool
}

// Screen is what the watcher looks at. The run never calls it from two goroutines at once.
type Screen interface {
	Start(commit string, p record.Profile)
	Progress(Progress)
	Final(Summary)
}

// TextScreen is the stand-in screen.
type TextScreen struct{ w io.Writer }

// NewTextScreen writes to w.
func NewTextScreen(w io.Writer) Screen { return TextScreen{w} }

const columns = 80

// clip cuts a line of plain ASCII to the screen's width.
func clip(s string) string {
	r := []rune(s)
	if len(r) <= columns {
		return s
	}
	return string(r[:columns-3]) + "..."
}

func (s TextScreen) line(format string, args ...any) {
	_, _ = fmt.Fprintln(s.w, clip(fmt.Sprintf(format, args...)))
}

func mmss(d time.Duration) string {
	n := int(d.Round(time.Second).Seconds())
	return fmt.Sprintf("%02d:%02d", n/60, n%60)
}

// Start prints the head of the screen.
func (s TextScreen) Start(commit string, p record.Profile) {
	s.line("Commit %.7s. %d test mailboxes (no AI sessions) in %d containers on 1 host.", commit, p.Endpoints, p.Machines)
	s.line(`"accepted" = the server took the send.`)
	s.line(`"arrived" = handed to the receiving session.`)
	s.line("")
	s.line(" time   online  accepted  arrived  waiting  broken now")
}

// Progress prints one row.
func (s TextScreen) Progress(p Progress) {
	broken := p.Broken
	if broken == "" {
		broken = "-"
	}
	s.line("%6s  %6d  %8d  %7d  %7d  %s", mmss(p.Elapsed), p.Online, p.Accepted, p.Arrived, p.Waiting, broken)
}

// Final prints the six lines and the result.
func (s TextScreen) Final(f Summary) {
	s.line("")
	for _, l := range f.Lines {
		s.line("%s", l)
	}
	n := map[record.Status]int{}
	for _, c := range f.Checks {
		n[c.Status]++
	}
	s.line("")
	s.line("RESULT: %s (%d pass, %d fail, %d not run) in %s.", f.Result, n[record.Pass], n[record.Fail], n[record.NotRun],
		mmss(f.Elapsed))
	if f.RecordFile != "" {
		s.line("Record: %s", f.RecordFile)
	}
	if !f.Removed {
		s.line("NOT all containers were removed: see the log.")
	}
}
