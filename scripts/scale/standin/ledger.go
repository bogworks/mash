package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The ledger is one JSON object per line. These types are this program's own until the run's shared record types
// exist; only this file knows them.

// The values of Event.Event.
const (
	evOn      = "on"      // the session started; PID is its mash serve
	evOff     = "off"     // the session ended and its mash serve has exited
	evIdle    = "idle"    // a turn ended: nothing runs until a wake or a command
	evSent    = "sent"    // a send was made: OK says whether the server accepted it
	evArrived = "arrived" // a whole message was shown by the hook or returned by the read tool
	evWake    = "wake"    // a channel event came; Numbers is empty for a notice that announces no mail
	evError   = "error"   // the stand-in could not do something; Error says what
)

// Event is one ledger line. It never holds a body.
type Event struct {
	At          time.Time `json:"at"`
	Event       string    `json:"event"`
	Endpoint    string    `json:"endpoint"`
	Order       int       `json:"order,omitempty"` // arrived: 1, 2, ... as this endpoint got them, repeats included
	Mark        string    `json:"mark,omitempty"`
	From        string    `json:"from,omitempty"`
	To          string    `json:"to,omitempty"`
	Hash        string    `json:"hash,omitempty"`   // sha256 of the body without trailing newlines
	Number      int       `json:"number,omitempty"` // the message's number in the receiver's inbox
	Numbers     []int     `json:"numbers,omitempty"`
	Kind        string    `json:"kind,omitempty"`
	Trust       string    `json:"trust,omitempty"`
	Via         string    `json:"via,omitempty"` // arrived: "hook" or "read"
	Redelivered bool      `json:"redelivered,omitempty"`
	OK          *bool     `json:"ok,omitempty"`
	PID         int       `json:"pid,omitempty"`
	Error       string    `json:"error,omitempty"`
}

type ledger struct {
	mu       sync.Mutex
	w        io.Writer
	endpoint string
	order    int
	err      error // the first failed write: the ledger is then incomplete
}

func (l *ledger) write(e Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e.At, e.Endpoint = time.Now().UTC(), l.endpoint
	if e.Event == evArrived {
		l.order++
		e.Order = l.order
	}
	e.Error = redact(e.Error)
	b, err := json.Marshal(e)
	if err == nil {
		_, err = l.w.Write(append(b, '\n'))
	}
	if l.err == nil {
		l.err = err
	}
}

func (l *ledger) failed() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *ledger) fail(err error) { l.write(Event{Event: evError, Error: err.Error()}) }

// bodyHash is the hash both ends record: trailing newlines are left out, since mash does not show them.
func bodyHash(body string) string {
	s := sha256.Sum256([]byte(strings.TrimRight(body, "\n")))
	return hex.EncodeToString(s[:])
}

// secretRE is what must never reach any output: a seed, a JWT, or the armour of a key or a credentials file.
var secretRE = regexp.MustCompile(`S[ACNOUX][A-Z2-7]{40,}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*|-{3,}BEGIN [^\n]*`)

func redact(s string) string { return secretRE.ReplaceAllString(s, "[redacted]") }
