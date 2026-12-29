package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	channelMethod = "notifications/claude/channel"
	requestWait   = 60 * time.Second // for one MCP request; above mash's own call timeout
	stopWait      = 10 * time.Second // for serve to exit at each step of stopping it
)

// wake is one channel event, the thing that starts a turn in an idle session.
type wake struct {
	Text    string
	Numbers []int     // the meta's seqs; none for a notice that announces no mail
	At      time.Time // when it came, which may be during a turn
}

type reply struct {
	Result *struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// serveProc is a running `mash serve` and this end of its MCP stream.
type serveProc struct {
	cmd    *exec.Cmd
	wakes  chan wake
	exited chan struct{} // closed once the process is gone

	mu      sync.Mutex // in, pending and the line buffer
	in      io.WriteCloser
	pending map[int]chan reply
	nextID  int
	buf     []byte
}

// startServe runs command with args in env, its stderr going to log.
func startServe(command string, args, env []string, dir string, log io.Writer) (*serveProc, error) {
	p := &serveProc{cmd: exec.Command(command, args...), wakes: make(chan wake, 4096), exited: make(chan struct{}),
		pending: map[int]chan reply{}}
	p.cmd.Env, p.cmd.Dir, p.cmd.Stderr, p.cmd.Stdout = env, dir, log, p
	p.cmd.WaitDelay = stopWait
	in, err := p.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	p.in = in
	if err := p.cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

// Write takes serve's standard output; each line is one JSON-RPC message.
func (p *serveProc) Write(b []byte) (int, error) {
	p.mu.Lock()
	p.buf = append(p.buf, b...)
	var lines [][]byte
	for {
		i := bytes.IndexByte(p.buf, '\n')
		if i < 0 {
			break
		}
		lines = append(lines, bytes.Clone(p.buf[:i]))
		p.buf = p.buf[i+1:]
	}
	p.mu.Unlock()
	for _, l := range lines {
		p.line(l)
	}
	return len(b), nil
}

func (p *serveProc) line(l []byte) {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Content string         `json:"content"`
			Meta    map[string]any `json:"meta"`
		} `json:"params"`
	}
	if json.Unmarshal(l, &m) != nil {
		return
	}
	switch {
	case m.Method == channelMethod:
		w := wake{Text: m.Params.Content, At: time.Now()}
		seqs, _ := m.Params.Meta["seqs"].(string)
		for _, s := range strings.Split(seqs, ",") {
			if n, err := strconv.Atoi(s); err == nil {
				w.Numbers = append(w.Numbers, n)
			}
		}
		p.wakes <- w
	case m.Method != "" && m.ID != nil: // serve's own request, a ping
		_ = p.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}})
	case m.ID != nil:
		id, err := strconv.Atoi(string(m.ID))
		var r reply
		if err != nil || json.Unmarshal(l, &r) != nil {
			return
		}
		p.mu.Lock()
		ch := p.pending[id]
		delete(p.pending, id)
		p.mu.Unlock()
		if ch != nil {
			ch <- r
		}
	}
}

func (p *serveProc) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, err = p.in.Write(append(b, '\n'))
	return err
}

func (p *serveProc) request(ctx context.Context, method string, params any) (reply, error) {
	ch := make(chan reply, 1)
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	p.pending[id] = ch
	p.mu.Unlock()
	if err := p.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return reply{}, err
	}
	t := time.NewTimer(requestWait)
	defer t.Stop()
	select {
	case r := <-ch:
		if r.Error != nil {
			return r, errors.New(r.Error.Message)
		}
		return r, nil
	case <-t.C:
		return reply{}, fmt.Errorf("no answer to %s within %v", method, requestWait)
	case <-p.exited:
		return reply{}, errors.New("mash serve exited")
	case <-ctx.Done():
		return reply{}, ctx.Err()
	}
}

// handshake does what Claude Code does before it takes channel events.
func (p *serveProc) handshake(ctx context.Context) error {
	if _, err := p.request(ctx, "initialize", map[string]any{"protocolVersion": "2025-06-18",
		"capabilities": map[string]any{"experimental": map[string]any{"claude/channel": map[string]any{}}},
		"clientInfo":   map[string]any{"name": "standin", "version": "1"}}); err != nil {
		return err
	}
	if err := p.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return err
	}
	_, err := p.request(ctx, "tools/list", map[string]any{})
	return err
}

// call makes one tool call. A tool that reports an error is an error here.
func (p *serveProc) call(ctx context.Context, tool string, args map[string]any) (string, error) {
	r, err := p.request(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		return "", err
	}
	if r.Result == nil || len(r.Result.Content) == 0 {
		return "", fmt.Errorf("the %s tool returned nothing", tool)
	}
	if r.Result.IsError {
		return "", errors.New(r.Result.Content[0].Text)
	}
	return r.Result.Content[0].Text, nil
}

// stop ends the session as Claude Code does, by closing serve's input, and signals only the process it started.
func (p *serveProc) stop() {
	p.mu.Lock()
	_ = p.in.Close()
	p.mu.Unlock()
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		select {
		case <-p.exited:
			return
		case <-time.After(stopWait):
			_ = p.cmd.Process.Signal(sig)
		}
	}
	<-p.exited
}
