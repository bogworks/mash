//go:build e2e

// Package mailmodee2e holds E2E-001 of contracts/interactive-mail-mode.md: mash-mail as alice, read, answer, send, mail
// arriving by itself, a second holder refused, quit, reopen. It is behind the build tag e2e and is never built or run by
// CI; run.sh and container.sh say how to run it. AT-001 is checked in part by the same run: mash-mail is driven over pipes,
// not a pty, and every line it prints is measured for width and behaviour; the
// output is not compared with the target text as a golden file.
package mailmodee2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	alice = "acme.dev.alice"
	bob   = "acme.dev.bob"
)

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

var (
	bin     = env("E2E_BIN", "")
	work    = env("E2E_WORK", "")
	setup   = env("E2E_SETUP_SCRIPT", "../mash-local-nats-setup.sh")
	receipt = env("E2E_RECEIPT", "")
	commit  = os.Getenv("E2E_COMMIT")
)

var seedRE = regexp.MustCompile(`S[OANUCX][A-Z2-7]{20,}|eyJ[A-Za-z0-9_.=-]{20,}`)

var rmu sync.Mutex

// note appends to the receipt (seeds and JWTs scrubbed) and to the test log.
func note(t *testing.T, format string, a ...any) {
	t.Helper()
	s := seedRE.ReplaceAllString(fmt.Sprintf(format, a...), "<redacted>")
	t.Log(s)
	if receipt == "" {
		return
	}
	rmu.Lock()
	defer rmu.Unlock()
	if f, err := os.OpenFile(receipt, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		fmt.Fprintln(f, s)
		f.Close()
	}
}

// world is one NATS server and the config of the two endpoints.
type world struct {
	dir  string // the administrator's and the endpoints' config directory
	nats string // the server's directory: the administrator's credentials and the CA
	url  string
	ca   string
}

func (w *world) env(addr string) []string {
	return []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		"MASH_CONFIG_DIR=" + w.dir, "MASH_STATE_DIR=" + w.dir + "-state",
		"MASH_ENDPOINT=" + addr, "MASH_SERVER=" + w.url, "MASH_CA=" + w.ca,
		"MASH_CREDS=" + filepath.Join(w.dir, addr+".creds"),
	}
}

// run runs a command to the end and records it; stdout and stderr come back together.
func run(t *testing.T, envv []string, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	c.Env = envv
	var b bytes.Buffer
	c.Stdout, c.Stderr = &b, &b
	err := c.Run()
	rc := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			rc = -1
			b.WriteString(err.Error())
		}
	}
	note(t, "```\n$ %s\n%s\n(exit %d)\n```", strings.Join(args, " "), strings.TrimRight(b.String(), "\n"), rc)
	return b.String(), rc
}

var portRE = regexp.MustCompile(`servers: \[(?:tls|nats)://[^:\]]+:(\d+)\]`)

func newWorld(t *testing.T) *world {
	t.Helper()
	nats := filepath.Join(work, "nats")
	w := &world{dir: filepath.Join(work, "cfg"), nats: nats}
	base := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "MASH_CONFIG_DIR=" + w.dir, "MASH_STATE_DIR=" + w.dir + "-state"}
	out, rc := run(t, base, setup, "--dir", nats, "--owner", "acme")
	if rc != 0 || !strings.Contains(out, "started: nats-server") {
		t.Fatalf("the setup script did not start the server (exit %d)", rc)
	}
	t.Cleanup(func() { run(t, base, setup, "--dir", nats, "--stop") })
	yaml, err := os.ReadFile(filepath.Join(nats, "mash-setup.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := portRE.FindStringSubmatch(string(yaml))
	if m == nil {
		t.Fatal("no server address in mash-setup.yaml")
	}
	w.url, w.ca = "tls://127.0.0.1:"+m[1], filepath.Join(nats, "ca.pem")
	if _, rc := run(t, base, filepath.Join(bin, "mashctl"), "init", "--config", filepath.Join(nats, "mash-setup.yaml")); rc != 0 {
		t.Fatal("mashctl init failed")
	}
	for _, a := range []string{alice, bob} {
		if o, rc := run(t, base, filepath.Join(bin, "mashctl"), "endpoint", "create", a); rc != 0 || !strings.Contains(o, "Created endpoint "+a) {
			t.Fatalf("mashctl endpoint create %s failed", a)
		}
	}
	return w
}

// ---- mash-mail on pipes ----

type mailProc struct {
	t      *testing.T
	cmd    *exec.Cmd
	in     io.WriteCloser
	mu     sync.Mutex
	out    bytes.Buffer // everything printed to stdout
	errb   bytes.Buffer
	pos    int // expect looks from here on
	done   chan struct{}
	exited int
}

type lw struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lw) Write(p []byte) (int, error) { w.mu.Lock(); defer w.mu.Unlock(); return w.b.Write(p) }

func (w *world) startMail(t *testing.T, addr string) *mailProc {
	t.Helper()
	c := exec.Command(filepath.Join(bin, "mash-mail"))
	c.Env = w.env(addr)
	p := &mailProc{t: t, cmd: c, done: make(chan struct{})}
	p.in, _ = c.StdinPipe()
	c.Stdout, c.Stderr = lw{&p.mu, &p.out}, lw{&p.mu, &p.errb}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	note(t, "- started mash-mail as %s (pid %d), stdin and stdout on pipes", addr, c.Process.Pid)
	go func() {
		_ = c.Wait()
		p.mu.Lock()
		p.exited = c.ProcessState.ExitCode()
		p.mu.Unlock()
		close(p.done)
	}()
	return p
}

// expect waits up to 30 s for text in what mash-mail printed since the last expect, and returns what came up to and
// including it.
func (p *mailProc) expect(text string) string {
	p.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		p.mu.Lock()
		s := p.out.String()[p.pos:]
		i := strings.Index(s, text)
		if i >= 0 {
			p.pos += i + len(text)
			p.mu.Unlock()
			note(p.t, "- saw %q", text)
			return s[:i+len(text)]
		}
		p.mu.Unlock()
		if time.Now().After(deadline) {
			p.t.Fatalf("mash-mail did not print %q within 30 s; since the last match it printed:\n%s\nstderr:\n%s", text, s, p.stderr())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// pending is what was printed since the last expect.
func (p *mailProc) pending() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()[p.pos:]
}

func (p *mailProc) all() string { p.mu.Lock(); defer p.mu.Unlock(); return p.out.String() }

func (p *mailProc) stderr() string { p.mu.Lock(); defer p.mu.Unlock(); return p.errb.String() }

// typ writes one line, as a person would.
func (p *mailProc) typ(line string) {
	p.t.Helper()
	note(p.t, "- types %q", line)
	if _, err := io.WriteString(p.in, line+"\n"); err != nil {
		p.t.Fatalf("write to mash-mail: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
}

func (p *mailProc) wait(d time.Duration) int {
	p.t.Helper()
	select {
	case <-p.done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.exited
	case <-time.After(d):
		p.t.Fatalf("mash-mail did not exit within %v", d)
		return -1
	}
}

// stop ends a mash-mail that is still running (cleanup): stdin closed, then its recorded pid is signalled.
func (p *mailProc) stop() {
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.in.Close()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
		}
	}
}

// ---- inbox JSON ----

type msg struct {
	Number  int
	New     bool
	ReplyTo int
	Body    string
}

// inbox runs `mash inbox --json` as addr and returns its messages, found by walking the JSON for objects with a "number".
func (w *world) inbox(t *testing.T, addr string) []msg {
	t.Helper()
	out, rc := run(t, w.env(addr), filepath.Join(bin, "mash"), "inbox", "--json", "--limit", "100")
	if rc != 0 {
		t.Fatalf("mash inbox --json as %s failed (exit %d)", addr, rc)
	}
	var v any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("mash inbox --json is not JSON: %v", err)
	}
	var res []msg
	var walk func(any)
	walk = func(x any) {
		switch x := x.(type) {
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			if n, ok := x["number"].(float64); ok {
				m := msg{Number: int(n)}
				st, _ := x["state"].(string)
				m.New = st != "read"
				if r, ok := x["reply_to"].(float64); ok {
					m.ReplyTo = int(r)
				}
				m.Body = fmt.Sprint(x["body"], x["preview"], x["text"])
				res = append(res, m)
				return
			}
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
	return res
}

// ---- the inbox streams ----

// streamState is what an inbox stream's info says that INV-002 is about.
type streamState struct {
	config   string // the stream's Config section, as JSON with sorted keys
	msgs     int
	firstSeq int
}

// streamInfo is `nats stream info inbox-<flat> --json` as the administrator.
func (w *world) streamInfo(t *testing.T, addr string) streamState {
	t.Helper()
	flat := strings.ReplaceAll(addr, ".", "_")
	out, rc := run(t, []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")},
		filepath.Join(bin, "nats"), "--server", w.url, "--tlsca", w.ca,
		"--creds", filepath.Join(w.nats, "creds", "mashadmin.creds"), "stream", "info", "inbox-"+flat, "--json")
	if rc != 0 {
		t.Fatalf("nats stream info for %s failed (exit %d)", addr, rc)
	}
	var v struct {
		Config json.RawMessage `json:"config"`
		State  struct {
			Messages int `json:"messages"`
			FirstSeq int `json:"first_seq"`
		} `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || len(v.Config) == 0 {
		t.Fatalf("nats stream info for %s is not the expected JSON: %v", addr, err)
	}
	var cfg any
	if err := json.Unmarshal(v.Config, &cfg); err != nil {
		t.Fatal(err)
	}
	norm, _ := json.Marshal(cfg) // maps marshal with sorted keys
	return streamState{string(norm), v.State.Messages, v.State.FirstSeq}
}

// ---- the test ----

func TestE2E001(t *testing.T) {
	if bin == "" || work == "" {
		t.Skip("E2E_BIN and E2E_WORK are needed; run scripts/mailmodee2e/run.sh")
	}
	note(t, "\n## E2E-001: read, answer, send, a mail arrives, quit, reopen (commit %s)\n", commit)
	w := newWorld(t)
	mash := filepath.Join(bin, "mash")

	// 1. bob sends alice one message.
	if out, rc := run(t, w.env(bob), mash, "send", alice, "first from bob: are you there?"); rc != 0 {
		t.Fatalf("bob's send failed: %s", out)
	}

	// INV-002: the inbox streams as they are before mash-mail starts.
	streams := []string{alice, bob}
	before := map[string]streamState{}
	for _, a := range streams {
		before[a] = w.streamInfo(t, a)
	}

	// 2. mash-mail as alice: the announcement, read, reply.
	p := w.startMail(t, alice)
	t.Cleanup(p.stop)
	p.expect("New mail:")
	p.expect("first from bob")
	p.expect("\n? ")
	p.typ("1")
	got := p.expect("\n? ")
	if !strings.Contains(got, "> first from bob: are you there?") {
		t.Fatalf("message 1 not shown quoted with \"> \":\n%s", got)
	}
	p.typ("r 1")
	p.expect("Kind (task): ")
	p.typ("")
	p.expect("end with . on a line of its own")
	p.typ("yes, here. reply from alice")
	p.typ(".")
	p.expect("Mail sent (number")

	// 3. m acme.dev.bob, then bob sends a second message while it is open: it appears with no command typed.
	p.expect("\n? ")
	p.typ("m " + bob)
	p.expect("Kind (task): ")
	p.typ("")
	p.expect("end with . on a line of its own")
	p.typ("second from alice: a fresh message")
	p.typ(".")
	p.expect("Mail sent (number")
	p.expect("\n? ")
	if s := p.pending(); strings.Contains(s, "New mail:") {
		t.Fatalf("New mail: shown before bob sent the second message: %q", s)
	}
	if out, rc := run(t, w.env(bob), mash, "send", alice, "second from bob: still open?"); rc != 0 {
		t.Fatalf("bob's second send failed: %s", out)
	}
	p.expect("New mail:")
	p.expect("second from bob")
	note(t, "- the second message appeared with no command typed")
	p.expect("\n? ")

	// 4. while it is open: a second holder is refused; one-shot commands work and do not disturb it.
	p2 := w.startMail(t, alice)
	t.Cleanup(p2.stop)
	if rc := p2.wait(60 * time.Second); rc != 1 {
		t.Fatalf("the second mash-mail exited %d, want 1; stderr: %s", rc, p2.stderr())
	}
	if !strings.Contains(p2.stderr(), "is in use by another session") {
		t.Fatalf("the second mash-mail did not say it is in use by another session; stderr: %q", p2.stderr())
	}
	note(t, "- the second mash-mail exited 1: %s", strings.TrimSpace(p2.stderr()))
	if out, rc := run(t, w.env(alice), mash, "send", bob, "one-shot from alice while mash-mail is open"); rc != 0 {
		t.Fatalf("one-shot mash send as alice failed while mash-mail was open: %s", out)
	}
	ms := w.inbox(t, alice)
	if len(ms) < 2 {
		t.Fatalf("alice's inbox shows %d messages, want at least 2", len(ms))
	}
	for _, m := range ms {
		if m.New {
			t.Fatalf("message %d is still new in alice's inbox although mash-mail announced it", m.Number)
		}
	}
	note(t, "- alice's inbox: %d messages, none new", len(ms))
	select {
	case <-p.done:
		t.Fatalf("the first mash-mail exited during the one-shot commands")
	default:
	}
	if s := p.pending(); strings.Contains(s, "New mail:") {
		t.Fatalf("the open mash-mail printed New mail: for nothing new: %q", s)
	}

	// 5. quit, reopen: nothing new; h lists both messages without N.
	p.typ("q")
	if rc := p.wait(30 * time.Second); rc != 0 {
		t.Fatalf("mash-mail exited %d after q, want 0; stderr: %s", rc, p.stderr())
	}
	first := p.all()
	r := w.startMail(t, alice)
	t.Cleanup(r.stop)
	r.expect("\n? ")
	if s := r.all(); strings.Contains(s, "New mail:") {
		t.Fatalf("the reopen announced mail again:\n%s", s)
	}
	r.typ("h")
	h := r.expect("\n? ")
	for _, n := range []string{"first from bob", "second from bob"} {
		if !strings.Contains(h, n) {
			t.Fatalf("h on the reopen does not list %q:\n%s", n, h)
		}
	}
	nflag := regexp.MustCompile(`^\s*>?\s*N\b`)
	for _, l := range strings.Split(h, "\n") {
		if strings.Contains(l, "from bob") && nflag.MatchString(l) {
			t.Fatalf("a header carries the N flag after the reopen: %q", l)
		}
	}
	r.typ("q")
	if rc := r.wait(30 * time.Second); rc != 0 {
		t.Fatalf("the reopened mash-mail exited %d after q", rc)
	}

	// INV-002: nothing deleted or purged, no stream configuration changed.
	for _, a := range streams {
		after := w.streamInfo(t, a)
		if after.config != before[a].config {
			t.Errorf("the inbox stream of %s changed its configuration:\nbefore %s\nafter  %s", a, before[a].config, after.config)
		}
		if after.msgs < before[a].msgs || (before[a].msgs > 0 && after.firstSeq != before[a].firstSeq) { // an empty stream has first sequence 0
			t.Errorf("a message of %s was deleted or purged: messages %d -> %d, first sequence %d -> %d",
				a, before[a].msgs, after.msgs, before[a].firstSeq, after.firstSeq)
		}
		note(t, "- INV-002: %s inbox stream: configuration unchanged, messages %d -> %d, first sequence %d", a, before[a].msgs, after.msgs, after.firstSeq)
	}

	// 6. bob holds alice's messages, one with reply_to 1; no line mash-mail printed passes 80 columns (AT-001).
	bm := w.inbox(t, bob)
	replies := 0
	for _, m := range bm {
		// the list has no reply_to: read each message in full
		out, rc := run(t, w.env(bob), mash, "read", fmt.Sprint(m.Number), "--json")
		var full map[string]any
		if rc != 0 || json.Unmarshal([]byte(out), &full) != nil {
			t.Fatalf("mash read %d --json as bob failed (exit %d)", m.Number, rc)
		}
		if r, _ := full["reply_to"].(float64); r == 1 {
			replies++
		}
	}
	if replies != 1 {
		t.Fatalf("bob's inbox has %d messages with reply_to 1, want 1", replies)
	}
	if len(bm) < 2 {
		t.Fatalf("bob's inbox holds %d messages, want both of alice's (the reply and m)", len(bm))
	}
	note(t, "- bob holds %d messages, one with reply_to 1", len(bm))
	all := first + "\n" + r.all()
	long := 0
	for _, l := range strings.Split(all, "\n") {
		// On a terminal the person's Enter ends the prompt's line; on a pipe nothing echoes, so the prompt "? " that
		// precedes the output of a command is not part of that output's line.
		l = strings.TrimPrefix(strings.TrimRight(l, "\r"), "? ")
		if n := utf8.RuneCountInString(l); n > 80 {
			long++
			t.Errorf("a mash-mail line is %d columns: %q", n, l)
		}
	}
	note(t, "- AT-001: %d lines printed by mash-mail, %d past 80 columns", strings.Count(all, "\n"), long)
}
