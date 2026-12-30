package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
)

// Everything that depends on the stand-in program (scripts/scale/standin) is behind StandIn and Session.
//
// What is needed of the program, one process for each endpoint:
//
//	standin --endpoint A --creds F --server URL --ca F --mash F --plugin DIR --home DIR
//
// It starts with no session. It takes one JSON command a line on standard input, in the order given:
//
//	{"op":"on"}      start a session
//	{"op":"off"}     end it, with its mash serve
//	{"op":"send","to":"owner.group.name","mark":M,"text":T,"kind":"task","id":M}
//	{"op":"prompt"}  one turn of an idle session, as when its user types (the hook, then what it shows)
//
// The body of a send is M, with T on the lines after it. "id" is the send tool's key: the driver gives the mark, so
// every try of a mail has the same one. The program does one command at a time, and takes a wake between two of them,
// so a send that waits for its answer (up to 60 s) holds back what was said after it.
//
// It writes one JSON event a line to standard output; the driver writes the ledger from them:
//
//	{"at":RFC3339,"event":E,"endpoint":A,...} with E one of
//	"on"      pid                                     the session is up
//	"off"                                             it has ended and its mash serve is gone
//	"idle"                                            a turn ended; after "on", a prompt, a wake and a send of
//	                                                  a session that is on
//	"sent"    mark, to, hash, kind, ok, error         how a send command ended, once; outcome reads ok and error
//	"arrived" mark (the body's first line), from,     a whole message shown by the hook or given by the read
//	          hash, order, via "hook" or "read", kind tool, each time; order is 1, 2, 3... for the process
//	"wake"                                            a channel event came
//	"error"   error                                   what it could not do; an unknown op says "unknown command"
//
// hash is the sha256 of the body without trailing newlines. It exits when its standard input ends.

// What says which event a Report is.
type What string

// The events.
const (
	SessionOn  What = "on"
	SessionOff What = "off"
	TurnEnded  What = "idle"
	SentMail   What = "sent"
	Arrived    What = "arrived"
	Woken      What = "wake"
	Trouble    What = "error"
)

// Report is one thing a session says happened. The fields are those of the event.
type Report struct {
	At    time.Time `json:"at"`
	What  What      `json:"event"`
	Mark  string    `json:"mark"`
	From  string    `json:"from"`
	To    string    `json:"to"`
	Hash  string    `json:"hash"`
	Kind  string    `json:"kind"`
	Via   string    `json:"via"`
	Error string    `json:"error"`
	Order int       `json:"order"`
	OK    bool      `json:"ok"`
}

// The texts of a failed send that say what became of it.
const (
	mayHaveArrived = "may or may not have been delivered" // mash's own words for a send it cannot tell of
	toolAnswer     = "error: "                            // how every error that mash's send tool answers with begins
	sessionOff     = "the session is off"                 // the stand-in's own: nothing was sent
)

// outcome is how the send of a "sent" report ended. Refused is only what says that nothing was sent: an error that
// mash answered with, without mayHaveArrived, or a session that was off. Whatever else the stand-in gives is its own
// account of getting no answer (no answer in time, mash serve gone, the call cut off or its result empty), and so is
// any text not known here: the mail may have been taken.
func outcome(p Report) record.Outcome {
	switch {
	case p.OK:
		return record.Accepted
	case p.Error == sessionOff,
		strings.HasPrefix(p.Error, toolAnswer) && !strings.Contains(p.Error, mayHaveArrived):
		return record.Refused
	}
	return record.Unknown
}

// Session is the played agent session of one endpoint. The calls do not wait for the session to act: what comes of
// them is reported.
type Session interface {
	On()
	Off()
	Send(to, mark, text string, kind record.Kind) // the body is mark, a newline and text
	Prompt()
	Close() // ends the program and waits for it
}

// StandIn starts the program of one endpoint. report is called in the order of the events; exited is called only if
// the program ends, or its output cannot be read, before Close.
type StandIn interface {
	Start(ctx context.Context, e record.Endpoint, report func(Report), exited func(error)) (Session, error)
}

// PluginDir is where the plugin of the build under test is put on every machine.
const PluginDir = "/rig/plugin"

// Executor runs a program on a machine, as *rig.Rig does.
type Executor interface {
	Exec(ctx context.Context, m int, c rig.Command) (int, error)
}

type processStandIn struct {
	x      Executor
	server string
	log    io.Writer
}

// NewStandIn runs the stand-in program on the machines.
func NewStandIn(x Executor, serverURL string, log io.Writer) StandIn {
	return processStandIn{x, serverURL, log}
}

// closeWait lets the program finish a send that waits for its answer (60 s) and stop its mash serve (20 s).
const closeWait = 90 * time.Second

type process struct {
	mu       sync.Mutex
	closed   bool
	commands chan []byte
	done     chan struct{}
	cancel   context.CancelFunc
}

func (s processStandIn) Start(ctx context.Context, e record.Endpoint, report func(Report), exited func(error)) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	const config = rig.HomeDir + "/.config/mash/" // where `mash join` put them
	in, out := io.Pipe()
	// The program ends when its input does, not with ctx: ending ctx would only end the runtime's client.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &process{commands: make(chan []byte, 8192), done: make(chan struct{}), cancel: cancel}
	lines := &lineWriter{line: func(b []byte) {
		var r Report
		if err := json.Unmarshal(b, &r); err != nil || r.What == "" {
			exited(fmt.Errorf("the stand-in of %s wrote a line that is no event", e.Address))
			return
		}
		// The sessions that Close ends say "off": that is not one that ended by itself.
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if closed && r.What == SessionOff {
			return
		}
		report(r)
	}}
	cmd := rig.Command{Args: []string{rig.StandInPath, "--endpoint", e.Address, "--creds", config + e.Address + ".creds",
		"--server", s.server, "--ca", config + "ca.pem", "--mash", rig.BinDir + "/mash", "--plugin", PluginDir,
		"--home", rig.HomeDir + "/sessions/" + e.Address}, Stdin: in, Stdout: lines, Stderr: s.log}
	go func() {
		for c := range p.commands {
			if _, err := out.Write(c); err != nil {
				break
			}
		}
		_ = out.Close()
	}()
	go func() {
		defer close(p.done)
		code, err := s.x.Exec(runCtx, e.Machine, cmd)
		_ = in.CloseWithError(errors.New("the program ended"))
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if !closed {
			exited(fmt.Errorf("the stand-in of %s ended by itself (exit %d, %v)", e.Address, code, err))
		}
	}()
	return p, nil
}

func (p *process) say(c map[string]string) {
	b, err := json.Marshal(c)
	if err != nil {
		return // strings only: it cannot fail
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		select {
		case p.commands <- append(b, '\n'):
		default: // the program has stopped reading: what is missing shows in the ledger
		}
	}
}

func (p *process) On()     { p.say(map[string]string{"op": "on"}) }
func (p *process) Off()    { p.say(map[string]string{"op": "off"}) }
func (p *process) Prompt() { p.say(map[string]string{"op": "prompt"}) }
func (p *process) Send(to, mark, text string, kind record.Kind) {
	p.say(map[string]string{"op": "send", "to": to, "mark": mark, "text": text, "kind": string(kind), "id": mark})
}

func (p *process) Close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.commands)
	}
	p.mu.Unlock()
	t := time.NewTimer(closeWait)
	defer t.Stop()
	select {
	case <-p.done:
	case <-t.C:
		p.cancel()
		<-p.done
	}
	p.cancel()
}

// lineWriter calls line with each whole line written to it.
type lineWriter struct {
	buf  []byte
	line func([]byte)
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.buf = append(w.buf, b...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(b), nil
		}
		w.line(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
}
