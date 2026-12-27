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

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
)

// breakable is a proxy that breaks its connections and takes no new one while it is down. It tells when the server has
// a subscription it was asked to watch for: it follows that SUB line with a PING of its own and waits for the PONG.
type breakable struct {
	url     string
	mu      sync.Mutex
	down    bool
	conns   []net.Conn
	watch   string        // the subject watched for; "" for none
	sent    bool          // its SUB line and the PING went to the server
	has     chan struct{} // closed on the PONG after them
	trap    string        // a client line holding it is lost, and the connection with it; "" for none
	lose    bool          // the trapped line came: what follows is lost too, up to the PING that breaks the connection
	stalled bool          // the connections stay up and nothing is passed on, either way
	turned  int           // connections turned away while down
}

func newBreakable(t *testing.T, url string) *breakable {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &breakable{url: "nats://" + ln.Addr().String()}
	t.Cleanup(func() { _ = ln.Close(); p.setDown(true) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			if p.down {
				p.turned++
				_, _ = c.Close(), s.Close()
			} else {
				p.conns = append(p.conns, c, s)
				go p.lines(s, c, p.fromClient)
				go p.lines(c, s, p.fromServer)
			}
			p.mu.Unlock()
		}
	}()
	return p
}

// lines copies src to dst a line at a time, each through pass.
func (p *breakable) lines(dst, src net.Conn, pass func([]byte) []byte) {
	defer func() { _, _ = dst.Close(), src.Close() }()
	r := bufio.NewReader(src)
	for {
		line, err := r.ReadBytes('\n')
		if _, werr := dst.Write(pass(line)); err != nil || werr != nil {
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

func (p *breakable) setDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		p.cut()
	}
}

// cut breaks every connection; p.mu is held.
func (p *breakable) cut() {
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

// swallow loses the next client line that holds at, and breaks the connection at the PING that follows it.
func (p *breakable) swallow(at string) { p.mu.Lock(); defer p.mu.Unlock(); p.trap = at }

func (p *breakable) stall() { p.mu.Lock(); defer p.mu.Unlock(); p.stalled = true }

// turnedAway says whether a client has tried to connect again while the proxy was down.
func (p *breakable) turnedAway() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.turned > 0 }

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
	promptLost(t, false, "", "The connection is lost while the answer comes in", "one three\n")
}

// The end of the answer can go with the connection too: the silence that follows is told as a lost connection, not as
// a timeout. The command's deadline shortens the 60 s wait.
func TestPromptReplyWithItsEndLostFails(t *testing.T) {
	promptLost(t, true, "10s", "The connection is lost and no more of the answer comes", "one \n")
}

// promptLost runs a prompt whose connection is lost after the first piece of the answer. endLost: the rest of the
// answer and its end are sent while the asker is away, else its last piece and end after it is back.
func promptLost(t *testing.T, endLost bool, deadline, specCase, out string) {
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
	go func() {
		exit <- run([]string{"prompt", tTo("beta"), "hello"}, envFrom(w.env["alpha"]), strings.NewReader(""), &stdout, &stderr)
	}()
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
