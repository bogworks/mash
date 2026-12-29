package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/scripts/scale/record"
)

// turnSteps bounds the tool calls of one turn, so mail that is shown again and again cannot hold the session.
const turnSteps = 2000

// How often, and how far apart, a new session asks mash status whether its hooks deliver.
const (
	hookChecks     = 20
	hookCheckPause = 500 * time.Millisecond
)

// config is one endpoint: who it is and how it reaches the server.
type config struct {
	Endpoint, Creds, Server, CA string
	Mash, Plugin, Home          string
}

// session plays the agent session of one endpoint: it is off, or on with a mash serve and idle between turns. One
// goroutine uses it, as a session does one thing at a time.
type session struct {
	c      config
	p      plugin
	led    *ledger
	log    io.Writer // children's stderr, redacted
	starts int
	seen   map[int]bool // numbers already had whole, kept across off and on: the inbox keeps its numbers

	srv *serveProc // nil while off
	id  string
	env []string
}

func newSession(c config, p plugin, led *ledger, log io.Writer) *session {
	return &session{c: c, p: p, led: led, log: log, seen: map[int]bool{}}
}

// on starts a new session: the SessionStart hook, mash serve, and a first prompt with one tool call.
func (s *session) on(ctx context.Context) error {
	if s.srv != nil {
		return errors.New("the session is already on")
	}
	s.starts++
	s.id = fmt.Sprintf("standin-%s-%d", s.c.Endpoint, s.starts)
	s.env = childEnv(s.c, s.p, s.id)
	if _, err := s.runHook(ctx, "SessionStart"); err != nil {
		return err
	}
	srv, err := startServe(s.p.command, s.p.args, s.env, s.c.Home, s.log)
	if err != nil {
		return err
	}
	if err := srv.handshake(ctx); err != nil {
		srv.stop()
		return fmt.Errorf("mash serve did not complete the MCP handshake: %w", err)
	}
	s.srv = srv
	s.led.write(Event{Event: evOn, PID: srv.cmd.Process.Pid})
	s.turn(ctx, nil)
	s.checkHooks(ctx)
	s.end()
	return nil
}

// checkHooks asks mash status until it says that mail arrives by the hooks of this session, which it says only once a
// hook of the session has run since serve bound its mail folder. Each asking is a tool call, so a hook runs after it.
func (s *session) checkHooks(ctx context.Context) {
	var said string
	for range hookChecks {
		text, err := s.srv.call(ctx, "status", map[string]any{})
		if err != nil {
			said = err.Error()
		} else {
			said = text
			s.work(ctx, s.hook(ctx, "PostToolUse"))
			if strings.Contains(text, cmds.MailArrives) {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(hookCheckPause):
		}
	}
	s.led.fail(fmt.Errorf("hook delivery is not on; status says: %s", said))
}

// end ends a turn.
func (s *session) end() { s.led.write(Event{Event: evIdle}) }

// prompt is one turn of an idle session, as when its user types.
func (s *session) prompt(ctx context.Context) {
	if s.srv == nil {
		s.led.fail(errors.New("no prompt: the session is off"))
		return
	}
	s.turn(ctx, nil)
	s.end()
}

// off ends the session. It does nothing when the session is off.
func (s *session) off() {
	if s.srv == nil {
		return
	}
	s.srv.stop()
	s.srv = nil
	s.led.write(Event{Event: evOff})
}

// exited is closed when the session's serve is gone; nil (never ready) while off.
func (s *session) exited() <-chan struct{} {
	if s.srv == nil {
		return nil
	}
	return s.srv.exited
}

func (s *session) wakes() <-chan wake {
	if s.srv == nil {
		return nil
	}
	return s.srv.wakes
}

// woken is the turn a channel event starts in an idle session.
func (s *session) woken(ctx context.Context, w wake) {
	s.led.write(Event{At: w.At, Event: evWake})
	s.turn(ctx, &w)
	s.end()
}

// turn is a prompt: the UserPromptSubmit hook, then whatever the mail it shows leads to. When a wake announces mail
// and the hook shows none, the session reads what it was told of and has not had, as mash's instructions say.
func (s *session) turn(ctx context.Context, w *wake) {
	got := s.hook(ctx, "UserPromptSubmit")
	if w != nil && len(got.shown) == 0 && len(got.listed) == 0 {
		got.listed = w.Numbers
	}
	s.work(ctx, got)
}

type hookResult struct {
	shown  []message
	listed []int
}

// hook runs the plugin's hook for event and records the messages it showed whole.
func (s *session) hook(ctx context.Context, event string) hookResult {
	out, err := s.runHook(ctx, event)
	if err != nil {
		s.led.fail(err)
		return hookResult{}
	}
	shown, listed := parseHook(out)
	for _, m := range shown {
		s.arrived(m, record.ByHook)
	}
	return hookResult{shown: shown, listed: listed}
}

func (s *session) runHook(ctx context.Context, event string) ([]byte, error) {
	in := map[string]any{"session_id": s.id, "hook_event_name": event, "cwd": s.c.Home}
	switch event {
	case "PostToolUse":
		in["tool_name"] = "Bash"
	case "UserPromptSubmit":
		in["prompt"] = "go on"
	case "SessionStart":
		in["source"] = "startup"
	}
	return runHook(ctx, s.p.hooks[event], s.c.Home, s.env, in, s.log)
}

// work follows mail to the end of the turn: each message a digest listed is read with the read tool, and while the
// hook shows mail the session makes another tool call, after which the hook runs again.
func (s *session) work(ctx context.Context, got hookResult) {
	var toRead []int
	for steps := 0; ctx.Err() == nil; steps++ {
		for _, n := range got.listed {
			if !s.seen[n] {
				toRead = append(toRead, n)
			}
		}
		if len(toRead) == 0 && len(got.shown) == 0 {
			return
		}
		if steps == turnSteps {
			s.led.fail(fmt.Errorf("a turn did not end after %d tool calls", turnSteps))
			return
		}
		if len(toRead) > 0 {
			n := toRead[0]
			toRead = toRead[1:]
			got = hookResult{}
			if s.seen[n] || !s.read(ctx, n) {
				continue
			}
		}
		got = s.hook(ctx, "PostToolUse")
	}
}

func (s *session) read(ctx context.Context, number int) bool {
	text, err := s.srv.call(ctx, "read", map[string]any{"number": number})
	if err != nil {
		s.led.fail(fmt.Errorf("read %d: %w", number, err))
		return false
	}
	m, ok := parseRead(text)
	if !ok {
		s.led.fail(fmt.Errorf("read %d: the result is not a message", number))
		return false
	}
	s.arrived(m, record.ByRead)
	return true
}

// arrived records a message the session was handed, every time it is handed it. Its mark is the body's first line.
func (s *session) arrived(m message, how record.How) {
	s.seen[m.Number] = true
	mark, _, _ := strings.Cut(m.Body, "\n")
	s.led.write(Event{Event: evArrived, Mark: mark, From: m.From, Hash: bodyHash(m.Body), Kind: record.Kind(m.Kind), Via: how})
}

// outgoing is a mail to send. The body is Mark, with Text, if any, on the lines after it. ID, if any, is the send
// tool's key that makes a retry store nothing new.
type outgoing struct {
	To, Mark, Text, Kind, ID string
	Urgent                   bool
}

func (o outgoing) body() string {
	if o.Text == "" {
		return o.Mark
	}
	return o.Mark + "\n" + o.Text
}

// send sends with the send tool, once: a send that fails is reported as failed and not tried again.
func (s *session) send(ctx context.Context, o outgoing) {
	err := errors.New("the session is off")
	if s.srv != nil {
		args := map[string]any{"address": o.To, "message": o.body()}
		if o.Kind != "" {
			args["kind"] = o.Kind
		}
		if o.Urgent {
			args["urgent"] = true
		}
		if o.ID != "" {
			args["id"] = o.ID
		}
		_, err = s.srv.call(ctx, "send", args)
	}
	ok := err == nil
	e := Event{Event: evSent, Mark: o.Mark, To: o.To, Hash: bodyHash(o.body()), Kind: record.Kind(o.Kind), OK: &ok}
	if err != nil {
		e.Error = err.Error()
	}
	s.led.write(e)
	if s.srv == nil {
		return
	}
	if ok { // a hook runs after every tool call that succeeded
		s.work(ctx, s.hook(ctx, "PostToolUse"))
	}
	s.end()
}
