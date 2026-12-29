package main

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// What happened goes to standard output, one JSON line each. Whoever drives the stand-in reads it there and writes the
// run's ledger from it; the hash, the way of an arrival and its kind are those of the shared record types.

// The values of Event.Event.
const (
	evOn      = "on"      // the session started; PID is its mash serve
	evOff     = "off"     // the session ended and its mash serve has exited
	evIdle    = "idle"    // a turn ended: nothing runs until a wake or a command
	evSent    = "sent"    // the answer to a send command: OK says whether the server accepted it
	evArrived = "arrived" // a whole message was shown by the hook or returned by the read tool
	evWake    = "wake"    // a channel event came
	evError   = "error"   // the stand-in could not do something; Error says what
)

// Event is one line on standard output. It never holds a body.
type Event struct {
	At       time.Time   `json:"at"`
	Event    string      `json:"event"`
	Endpoint string      `json:"endpoint"`
	Order    int         `json:"order,omitempty"` // arrived: 1, 2, ... as this process got them, repeats included
	Mark     string      `json:"mark,omitempty"`
	From     string      `json:"from,omitempty"`
	To       string      `json:"to,omitempty"`
	Hash     string      `json:"hash,omitempty"` // of the body without trailing newlines
	Kind     record.Kind `json:"kind,omitempty"`
	Via      record.How  `json:"via,omitempty"`
	OK       *bool       `json:"ok,omitempty"`
	PID      int         `json:"pid,omitempty"`
	Error    string      `json:"error,omitempty"`
}

type ledger struct {
	mu       sync.Mutex
	out      io.Writer
	endpoint string
	order    int   // arrivals so far
	err      error // the first failed write: what was written is then incomplete
}

// write writes one event. An event without a time gets the time of the call.
func (l *ledger) write(e Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.At.IsZero() {
		e.At = time.Now()
	}
	e.At, e.Endpoint = e.At.UTC(), l.endpoint
	if e.Event == evArrived {
		l.order++
		e.Order = l.order
	}
	e.Error = redact(e.Error)
	b, err := json.Marshal(e)
	if err == nil {
		_, err = l.out.Write(append(b, '\n'))
	}
	if l.err == nil {
		l.err = err
	}
}

func (l *ledger) fail(err error) { l.write(Event{Event: evError, Error: err.Error()}) }

func (l *ledger) failed() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// bodyHash is the hash both ends report: trailing newlines are left out, since mash does not show them.
func bodyHash(body string) string { return record.BodySHA256(strings.TrimRight(body, "\n")) }

// secretRE is what must never reach any output: a seed, a JWT, or the armour of a key or a credentials file.
var secretRE = regexp.MustCompile(`S[ACNOUX][A-Z2-7]{40,}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*|-{3,}BEGIN [^\n]*`)

func redact(s string) string { return secretRE.ReplaceAllString(s, "[redacted]") }
