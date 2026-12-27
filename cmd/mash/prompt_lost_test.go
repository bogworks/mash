package main

import (
	"bufio"
	"bytes"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/micro"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
)

// breakable is a proxy that breaks its connections and takes no new one while it is down. Nothing listens then, so a
// try to connect is refused: nats.go counts one that is accepted and closed as a reconnect. It tells when the server
// has a subscription it was asked to watch for: it follows that SUB line with a PING of its own and waits for the PONG.
type breakable struct {
	t       *testing.T
	url     string
	addr    string
	server  string
	mu      sync.Mutex
	ln      net.Listener // nil while down
	conns   []link
	watch   string        // the subject watched for; "" for none
	sent    bool          // its SUB line and the PING went to the server
	has     chan struct{} // closed on the PONG after them
	trap    string        // a client line holding it is lost, and the connection with it; "" for none
	lose    bool          // the trapped line came: what follows is lost too, up to the PING that breaks the connection
	stalled bool          // the connections stay up and nothing is passed on, either way
}

// link is one connection through the proxy.
type link struct {
	c    *net.TCPConn  // to the client
	s    net.Conn      // to the server
	read chan struct{} // closed when no more is read from the client
}

func newBreakable(t *testing.T, url string) *breakable {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &breakable{t: t, url: "nats://" + ln.Addr().String(), addr: ln.Addr().String(),
		server: strings.TrimPrefix(url, "nats://"), ln: ln}
	t.Cleanup(func() { p.setDown(true) })
	go p.accept(ln)
	return p
}

func (p *breakable) accept(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s, err := net.Dial("tcp", p.server)
		if err != nil {
			_ = c.Close()
			continue
		}
		p.mu.Lock()
		if p.ln != ln { // down since it was accepted
			_, _ = c.Close(), s.Close()
		} else {
			l := link{c.(*net.TCPConn), s, make(chan struct{})}
			p.conns = append(p.conns, l)
			go func() {
				p.lines(l.s, l.c, p.fromClient)
				_, _ = l.c.Close(), l.s.Close()
				close(l.read)
			}()
			go func() {
				p.lines(l.c, l.s, p.fromServer)
				_, _ = l.c.CloseWrite(), l.s.Close()
			}()
		}
		p.mu.Unlock()
	}
}

// lines copies src to dst a line at a time, each through pass, until src ends.
func (p *breakable) lines(dst, src net.Conn, pass func([]byte) []byte) {
	r := bufio.NewReader(src)
	for {
		line, err := r.ReadBytes('\n')
		_, _ = dst.Write(pass(line))
		if err != nil {
			return
		}
	}
}

func (p *breakable) fromClient(line []byte) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stalled {
		return nil
	}
	if p.trap != "" && bytes.Contains(line, []byte(p.trap)) {
		p.trap, p.lose = "", true
	}
	if p.lose {
		// The break waits for the PING of the client's flush, so that the flush is under way when it comes.
		if string(line) == "PING\r\n" {
			p.lose = false
			p.stopListening()
			p.cut()
		}
		return nil
	}
	if p.watch != "" && !p.sent && bytes.HasPrefix(line, []byte("SUB "+p.watch+" ")) {
		p.sent = true
		return append(line, "PING\r\n"...)
	}
	return line
}

func (p *breakable) fromServer(line []byte) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stalled {
		return nil
	}
	if p.sent && p.watch != "" && string(line) == "PONG\r\n" {
		p.watch = ""
		close(p.has)
	}
	return line
}

// subscribed is closed once the server has a subscription to subject made from now on.
func (p *breakable) subscribed(subject string) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.watch, p.sent, p.has = subject, false, make(chan struct{})
	return p.has
}

// setDown true breaks every connection and returns when each client knows it; false listens again.
func (p *breakable) setDown(down bool) {
	p.t.Helper()
	if !down {
		p.listen()
		return
	}
	p.mu.Lock()
	p.stopListening()
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for _, l := range conns {
		_, _ = l.s.Close(), l.c.CloseWrite()
	}
	// nats.go v1.56.0 processOpErr sets RECONNECTING and closes the connection under the client's lock: once the
	// client's side is closed, the client says that it is not connected.
	limit := time.After(30 * time.Second)
	for _, l := range conns {
		select {
		case <-l.read:
		case <-limit:
			for _, l := range conns {
				_ = l.c.Close()
			}
			p.t.Fatal("a client did not close its connection")
		}
	}
}

func (p *breakable) listen() {
	p.t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		ln, err := net.Listen("tcp", p.addr)
		if err == nil {
			p.mu.Lock()
			p.ln = ln
			p.mu.Unlock()
			go p.accept(ln)
			return
		}
		if time.Now().After(end) {
			p.t.Fatal(err)
		}
	}
}

// stopListening refuses every new try to connect; p.mu is held.
func (p *breakable) stopListening() {
	if p.ln != nil {
		_ = p.ln.Close()
		p.ln = nil
	}
}

// cut breaks every connection; p.mu is held.
func (p *breakable) cut() {
	for _, l := range p.conns {
		_, _ = l.c.Close(), l.s.Close()
	}
	p.conns = nil
}

// swallow loses the next client line that holds at, and at the PING that follows it breaks the connection and goes
// down.
func (p *breakable) swallow(at string) { p.mu.Lock(); defer p.mu.Unlock(); p.trap = at }

func (p *breakable) stall() { p.mu.Lock(); defer p.mu.Unlock(); p.stalled = true }

type outBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *outBuf) Write(p []byte) (int, error) { o.mu.Lock(); defer o.mu.Unlock(); return o.b.Write(p) }
func (o *outBuf) String() string              { o.mu.Lock(); defer o.mu.Unlock(); return o.b.String() }

// promptTarget is a world in which beta is found as a prompt target; the test adds what answers.
func promptTarget(t *testing.T) (*world, *nats.Conn, micro.Service, string) {
	t.Helper()
	w := newWorld(t, "alpha", "beta")
	creds := w.env["beta"]["MASH_CREDS"]
	target := w.e.ConnAs(t, creds, "beta")
	subj := mustSubj(tAddr("beta")).Prompt
	id, err := sapsdk.IdentityFromCredsAt(creds, mustReadFile(t, creds))
	if err != nil {
		t.Fatal(err)
	}
	bob := tAddr("beta")
	sig, err := id.IDSig(sap.AgentName, bob.Owner, subj)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := micro.AddService(target, micro.Config{
		Name: sap.ServiceName, Version: "0.0.1",
		Metadata: map[string]string{"agent": sap.AgentName, "owner": bob.Owner, "group": bob.Group,
			"instance": bob.Instance, "protocol_version": sap.ProtocolVersion, "user_nkey": id.User,
			"account": id.Account, "id_sig": sig},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Stop() })
	return w, target, svc, subj
}

// A connection lost while the answer comes in can take pieces with it although the end arrives: the command says so
// and fails. What arrived stays on stdout.
func TestPromptReplyWithALostConnectionFails(t *testing.T) {
	promptLost(t, false, "", "The connection is lost while the answer comes in", "one three\n", nil)
}

// An answer with gaps is still told as one when the signal is already there.
func TestPromptAnswerWithGapsKeepsItsTextUnderASignal(t *testing.T) {
	promptLost(t, false, "", "The connection is lost while the answer comes in", "one three\n", newLateSignal())
}

// The end of the answer can go with the connection too: the silence that follows is told as a lost connection, not as
// a timeout. The command's deadline shortens the 60 s wait and leaves room for two of the client's 2 to 7 s waits
// between tries to connect.
func TestPromptReplyWithItsEndLostFails(t *testing.T) {
	promptLost(t, true, "30s", "The connection is lost and no more of the answer comes", "one \n", nil)
}

// promptLost runs a prompt whose connection is lost after the first piece of the answer. endLost: the rest of the
// answer and its end are sent while the asker is away, else its last piece and end after it is back. With sig, the
// signal is there from the moment the asker is back.
func promptLost(t *testing.T, endLost bool, deadline, specCase, out string, sig *lateSignal) {
	t.Helper()
	w, target, svc, subj := promptTarget(t)
	if deadline != "" {
		w.env["alpha"]["MASH_CLI_TIMEOUT"] = deadline
	}
	asked := make(chan string, 1)
	if err := svc.AddEndpoint("prompt", micro.HandlerFunc(func(r micro.Request) { asked <- r.Reply() }),
		micro.WithEndpointSubject(subj), micro.WithEndpointQueueGroup(sap.QueueGroup)); err != nil {
		t.Fatal(err)
	}
	if err := target.Flush(); err != nil {
		t.Fatal(err)
	}
	proxy := newBreakable(t, w.env["alpha"]["MASH_SERVER"])
	w.env["alpha"]["MASH_SERVER"] = proxy.url

	var stdout, stderr outBuf
	exit := make(chan int, 1)
	args, env := []string{"prompt", tTo("beta"), "hello"}, envFrom(w.env["alpha"])
	start := func() int { return run(args, env, strings.NewReader(""), &stdout, &stderr) }
	if sig != nil {
		cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
		if err != nil {
			t.Fatal(err)
		}
		start = func() int { return cli(sig, cfg, args, strings.NewReader(""), &stdout, &stderr) }
	}
	go func() { exit <- start() }()
	var reply string
	select {
	case reply = <-asked:
	case <-time.After(30 * time.Second):
		t.Fatalf("no prompt: %s", stderr.String())
	}
	say := func(s string) {
		t.Helper()
		if err := target.Publish(reply, []byte(`{"type":"response","data":"`+s+`"}`)); err != nil {
			t.Fatal(err)
		}
		if err := target.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("timed out waiting for " + what)
			}
		}
	}
	say("one ")
	wait("the first piece", func() bool { return stdout.String() == "one " })
	proxy.setDown(true)
	end := func() {
		t.Helper()
		say("three")
		if err := target.Publish(reply, nil); err != nil {
			t.Fatal(err)
		}
		if err := target.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	say("two ") // the asker is away: nobody gets it
	if endLost {
		end()
	}
	back := proxy.subscribed(reply)
	proxy.setDown(false)
	select {
	case <-back:
	case <-time.After(30 * time.Second):
		t.Fatal("the asker's subscription did not come back")
	}
	if sig != nil {
		sig.came.Store(true)
	}
	if !endLost {
		end()
	}
	var code int
	select {
	case code = <-exit:
	case <-time.After(30 * time.Second):
		t.Fatal("the command did not end")
	}
	c, ok := specCases(t, "prompt")[specCase]
	if !ok {
		t.Fatalf("spec/mash.json has no case %q", specCase)
	}
	if c.Stream != "stderr" || code != c.Exit || stdout.String() != out || !strings.HasSuffix(stderr.String(), c.Text+"\n") {
		t.Errorf("want exit %d, stderr %q; got exit %d, stdout %q, stderr %q", c.Exit, c.Text, code, stdout.String(), stderr.String())
	}
}

// With no break the command ends well and says nothing on stderr.
func TestPromptReplyWithoutABreakIsQuiet(t *testing.T) {
	w, target, svc, subj := promptTarget(t)
	if err := svc.AddEndpoint("prompt", micro.HandlerFunc(func(r micro.Request) {
		_ = target.Publish(r.Reply(), []byte(`{"type":"response","data":"whole"}`))
		_ = target.Publish(r.Reply(), nil)
	}), micro.WithEndpointSubject(subj), micro.WithEndpointQueueGroup(sap.QueueGroup)); err != nil {
		t.Fatal(err)
	}
	if err := target.Flush(); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"prompt", tTo("beta"), "hello"}, envFrom(w.env["alpha"]), strings.NewReader(""), &stdout, &stderr)
	if errs := withoutPlainWarning(stderr.String()); code != 0 || stdout.String() != "whole\n" || errs != "" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout.String(), errs)
	}
}

// With no break, an answer that does not come is still told as a timeout.
func TestPromptSilenceWithoutABreakIsATimeout(t *testing.T) {
	w, target, svc, subj := promptTarget(t)
	if err := svc.AddEndpoint("prompt", micro.HandlerFunc(func(micro.Request) {}),
		micro.WithEndpointSubject(subj), micro.WithEndpointQueueGroup(sap.QueueGroup)); err != nil {
		t.Fatal(err)
	}
	if err := target.Flush(); err != nil {
		t.Fatal(err)
	}
	w.env["alpha"]["MASH_CLI_TIMEOUT"] = "10s"
	var stdout, stderr bytes.Buffer
	code := run([]string{"prompt", tTo("beta"), "hello"}, envFrom(w.env["alpha"]), strings.NewReader(""), &stdout, &stderr)
	if code != 1 || stdout.String() != "" || !strings.Contains(stderr.String(), "error: prompt: no reply chunk within ") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
}
