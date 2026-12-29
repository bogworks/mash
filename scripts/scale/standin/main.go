// Command standin plays the agent session of one mash endpoint for the scale test, and nothing else: the plugin's
// hooks, `mash serve` and the MCP tools it uses are the real ones.
//
// It starts off. It takes one JSON command per line on standard input:
//
//	{"op":"on"}                     start a session
//	{"op":"off"}                    end it
//	{"op":"send","to":"owner.group.name","mark":"m1","text":"...","kind":"task","urgent":false}
//	{"op":"quit"}                   end it and exit (as the end of input does)
//
// and writes its ledger, one JSON event per line, to --ledger or standard output. Between commands a session that is
// on is idle, and a channel event from mash serve wakes it. A mark is one line and unique in the run.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "standin:", redact(err.Error()))
		os.Exit(1)
	}
}

type command struct {
	Op     string `json:"op"`
	To     string `json:"to"`
	Mark   string `json:"mark"`
	Text   string `json:"text"`
	Kind   string `json:"kind"`
	Urgent bool   `json:"urgent"`
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) (err error) {
	var c config
	var ledgerPath string
	fs := flag.NewFlagSet("standin", flag.ContinueOnError)
	for _, f := range []struct {
		p           *string
		name, usage string
	}{
		{&c.Endpoint, "endpoint", "owner.group.name"},
		{&c.Creds, "creds", "the endpoint's credentials file"},
		{&c.Server, "server", "the server's URL"},
		{&c.CA, "ca", "the CA file of the server's certificate"},
		{&c.Mash, "mash", "the mash binary under test"},
		{&c.Plugin, "plugin", "the plugin directory"},
		{&c.Home, "home", "a directory of the endpoint's own, used as HOME"},
		{&ledgerPath, "ledger", "the file to append the ledger to (default standard output)"},
	} {
		fs.StringVar(f.p, f.name, "", f.usage)
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	for _, p := range []*string{&c.Endpoint, &c.Creds, &c.Server, &c.CA, &c.Mash, &c.Plugin, &c.Home} {
		if *p == "" {
			return errors.New("--endpoint, --creds, --server, --ca, --mash, --plugin and --home are all needed")
		}
	}
	// Children run in the home directory, so every path is made absolute.
	for _, p := range []*string{&c.Creds, &c.CA, &c.Mash, &c.Plugin, &c.Home} {
		if *p, err = filepath.Abs(*p); err != nil {
			return err
		}
	}
	pl, err := loadPlugin(c.Plugin)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.Home, 0o700); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(c.Home, "standin-children.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	out := stdout
	if ledgerPath != "" {
		f, err := os.OpenFile(ledgerPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}
	led := &ledger{w: out, endpoint: c.Endpoint}
	log := &redactor{w: logFile}
	s := newSession(c, pl, led, log)
	drive(ctx, s, commands(stdin, led))
	return led.failed()
}

// commands reads standard input, without making the sender wait for a turn to end.
func commands(r io.Reader, led *ledger) <-chan command {
	ch := make(chan command, 4096)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(r)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var c command
			if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
				led.fail(fmt.Errorf("a command is not JSON: %w", err))
				continue
			}
			ch <- c
		}
		if err := sc.Err(); err != nil {
			led.fail(err)
		}
	}()
	return ch
}

func drive(ctx context.Context, s *session, cmds <-chan command) {
	defer s.off()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.exited():
			s.led.fail(errors.New("mash serve exited by itself"))
			s.off()
		case w := <-s.wakes():
			s.woken(ctx, w)
		case c, ok := <-cmds:
			if !ok || c.Op == "quit" {
				return
			}
			switch c.Op {
			case "on":
				if err := s.on(ctx); err != nil {
					s.led.fail(err)
				}
			case "off":
				s.off()
			case "send":
				s.send(ctx, outgoing{To: c.To, Mark: c.Mark, Text: c.Text, Kind: c.Kind, Urgent: c.Urgent})
			default:
				s.led.fail(fmt.Errorf("unknown command %q", c.Op))
			}
		}
	}
}

// redactor writes whole lines with any secret taken out.
type redactor struct {
	mu  sync.Mutex
	w   io.Writer
	buf []byte
}

func (r *redactor) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, b...)
	if i := bytes.LastIndexByte(r.buf, '\n'); i >= 0 {
		if _, err := io.WriteString(r.w, redact(string(r.buf[:i+1]))); err != nil {
			return 0, err
		}
		r.buf = r.buf[i+1:]
	}
	return len(b), nil
}
