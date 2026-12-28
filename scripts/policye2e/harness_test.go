//go:build e2e

// Package policye2e holds the end-to-end tests of the 0.6.0 security policy (contracts/0.6.0-security-policy-e2e-addendum.md).
// It is behind the build tag e2e: lint.yml vets it on every change
// and nightly.yml runs it on main (ADR 0326). The tests drive real nats-server, mash and mashctl
// binaries and real endpoints; see run.sh for how to run them.
package policye2e

import (
	"bufio"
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
)

// settings are read from the environment once; every one has a default that runs everything on this host.
type settings struct {
	Bin         string // E2E_BIN: the directory with mash, mashctl, policymigrate, nats-server and nats
	Work        string // E2E_WORK: where each deployment keeps its files (new directories only)
	OldBin      string // E2E_OLD_BIN: the directory with the released v0.6.6 mash and mashctl (AT-008 fails a full run when empty)
	OldVersion  string // E2E_OLD_VERSION: the version the released build reports (default v0.6.6)
	Run         string // E2E_RUN: the go test -run pattern ("" is the full suite)
	SetupScript string // E2E_SETUP_SCRIPT: scripts/mash-local-nats-setup.sh
	EndpointSSH string // E2E_ENDPOINT_SSH: user@host of the endpoint host (mash-b); empty runs the endpoints on this host
	EndpointDir string // E2E_ENDPOINT_DIR: a directory on the endpoint host that the run may fill (two-host default: under that host's own home, see endpointSetup)
	Stamp       string // the run's timestamp, used in default directory names
	Receipt     string // E2E_RECEIPT: the receipt file
	Commit      string // E2E_COMMIT: the commit under test
	Debug       bool   // E2E_DEBUG: also echo the receipt on stderr
}

var cfg = loadSettings()

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func loadSettings() settings {
	home, _ := os.UserHomeDir()
	stamp := time.Now().UTC().Format("20060102-150405")
	w := env("E2E_WORK", filepath.Join(home, "policye2e-"+stamp))
	s := settings{
		Bin:         env("E2E_BIN", filepath.Join(w, "bin")),
		OldBin:      os.Getenv("E2E_OLD_BIN"),
		OldVersion:  env("E2E_OLD_VERSION", "v0.6.6"),
		Run:         os.Getenv("E2E_RUN"),
		Work:        w,
		Stamp:       stamp,
		SetupScript: env("E2E_SETUP_SCRIPT", "../mash-local-nats-setup.sh"),
		EndpointSSH: os.Getenv("E2E_ENDPOINT_SSH"),
		EndpointDir: os.Getenv("E2E_ENDPOINT_DIR"),
		Commit:      os.Getenv("E2E_COMMIT"),
		Debug:       os.Getenv("E2E_DEBUG") != "",
	}
	if s.EndpointDir == "" && s.EndpointSSH == "" {
		s.EndpointDir = filepath.Join(w, "endpoint-host")
	}
	s.Receipt = env("E2E_RECEIPT", filepath.Join(w, "receipt.md"))
	if abs, err := filepath.Abs(s.SetupScript); err == nil {
		s.SetupScript = abs
	}
	return s
}

var (
	epSetupOnce sync.Once
	epHome      string // the endpoint host's own home, read once over ssh (two-host runs only)
	epDirOnce   string // the endpoint directory in use
	epSetupErr  string
)

// endpointSetup resolves, once, the endpoint host's home and the endpoint directory. On one host it is a no-op. On two
// hosts the home is the endpoint host's own ($HOME there, not the driver's), and an unset E2E_ENDPOINT_DIR defaults to
// <that home>/policye2e-<stamp>. It fails the test if the remote home cannot be read.
func endpointSetup(t *testing.T) string {
	t.Helper()
	epSetupOnce.Do(func() {
		epDirOnce = cfg.EndpointDir
		if cfg.EndpointSSH == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		h := host{name: "mash-b", ssh: cfg.EndpointSSH}
		r := h.run(ctx, nil, "sh", "-c", `printf %s "$HOME"`)
		home := strings.TrimSpace(r.Out)
		if r.RC != 0 || home == "" || !strings.HasPrefix(home, "/") || strings.ContainsAny(home, "\n ") {
			epSetupErr = fmt.Sprintf("could not read the home directory of the endpoint host %s over ssh (exit %d, output %q)", cfg.EndpointSSH, r.RC, r.Out)
			return
		}
		epHome = home
		if epDirOnce == "" {
			epDirOnce = filepath.Join(home, "policye2e-endpoint-"+cfg.Stamp)
		}
	})
	if epSetupErr != "" {
		t.Fatal(epSetupErr)
	}
	return epDirOnce
}

// ---- the receipt ----

var (
	seedRE = regexp.MustCompile(`S[OANUCX][A-Z2-7]{20,}`)
	jwtRE  = regexp.MustCompile(`eyJ[A-Za-z0-9_.=-]+`)
)

// scrub removes seeds and JWTs from text that is going into the receipt.
func scrub(s string) string {
	return jwtRE.ReplaceAllString(seedRE.ReplaceAllString(s, "<seed-redacted>"), "<jwt-redacted>")
}

type receiptFile struct {
	mu sync.Mutex
	f  *os.File
}

var receipt receiptFile

func (r *receiptFile) write(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		if err := os.MkdirAll(filepath.Dir(cfg.Receipt), 0o700); err != nil {
			panic(err)
		}
		f, err := os.OpenFile(cfg.Receipt, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			panic(err)
		}
		r.f = f
	}
	s = scrub(s)
	_, _ = io.WriteString(r.f, s)
	if cfg.Debug {
		_, _ = io.WriteString(os.Stderr, s)
	}
}

func note(format string, a ...any) { receipt.write(fmt.Sprintf(format, a...) + "\n") }

// ---- hosts ----

// host runs commands on this host (ssh == "") or on the endpoint host over ssh.
type host struct {
	name string
	ssh  string
}

func (h host) local() bool { return h.ssh == "" }

var sshOpts = []string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=15"}

// quote is a POSIX single-quote of s.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// cmd builds the command that runs args with env on h. The environment is passed with env(1) so it works over ssh.
func (h host) cmd(ctx context.Context, envv []string, args ...string) *exec.Cmd {
	if h.local() {
		c := exec.CommandContext(ctx, "env", append(append([]string{"-u", "MASH_ENDPOINT", "-u", "MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"}, envv...), args...)...)
		return c
	}
	var b strings.Builder
	b.WriteString("env -u MASH_ENDPOINT")
	for _, e := range envv {
		b.WriteString(" " + quote(e))
	}
	for _, a := range args {
		b.WriteString(" " + quote(a))
	}
	return exec.CommandContext(ctx, "ssh", append(append([]string{}, sshOpts...), h.ssh, b.String())...)
}

// show is the command line as the receipt prints it.
func (h host) show(envv []string, args ...string) string {
	var out []string
	for _, e := range envv {
		k, _, _ := strings.Cut(e, "=")
		if k == "PATH" || k == "HOME" {
			continue
		}
		out = append(out, e)
	}
	out = append(out, args...)
	where := ""
	if !h.local() {
		where = "[" + h.name + "] "
	}
	return where + strings.Join(out, " ")
}

// result is what a command did.
type result struct {
	Out string // stdout and stderr together, in order
	RC  int
}

// run runs a command to the end, records it and its output in the receipt, and returns what it did. It never fails the
// test: the caller decides what the result means.
func (h host) run(ctx context.Context, envv []string, args ...string) result {
	c := h.cmd(ctx, envv, args...)
	var buf bytes.Buffer
	c.Stdout, c.Stderr = &buf, &buf
	err := c.Run()
	rc := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			rc = -1
			buf.WriteString("\n" + err.Error() + "\n")
		}
	}
	recordCommand(h.show(envv, args...), buf.String(), rc)
	return result{Out: buf.String(), RC: rc}
}

func recordCommand(line, out string, rc int) {
	out = strings.TrimRight(out, "\n")
	if len(out) > 6000 {
		out = out[:6000] + "\n... (output cut)"
	}
	receipt.write(fmt.Sprintf("```\n$ %s\n%s\n(exit %d)\n```\n\n", line, out, rc))
}

// put writes data to path on h (parent directories made, mode set).
func (h host) put(ctx context.Context, path string, data []byte, mode os.FileMode) error {
	if h.local() {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, data, mode)
	}
	c := exec.CommandContext(ctx, "ssh", append(append([]string{}, sshOpts...), h.ssh,
		fmt.Sprintf("umask 077; mkdir -p %s && cat > %s && chmod %o %s", quote(filepath.Dir(path)), quote(path), mode, quote(path)))...)
	c.Stdin = bytes.NewReader(data)
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("put %s on %s: %v: %s", path, h.ssh, err, out)
	}
	return nil
}

// get reads path on h.
func (h host) get(ctx context.Context, path string) ([]byte, error) {
	if h.local() {
		return os.ReadFile(path)
	}
	c := exec.CommandContext(ctx, "ssh", append(append([]string{}, sshOpts...), h.ssh, "cat "+quote(path))...)
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("get %s from %s: %v", path, h.ssh, err)
	}
	return out, nil
}

// putFile copies the local file src to path on h.
func (h host) putFile(ctx context.Context, src, path string, mode os.FileMode) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return h.put(ctx, path, b, mode)
}

// ---- long-lived mash serve processes, driven as an MCP client ----

// event is one channel notification of a serve.
type event struct {
	Text      string
	RequestID string // set for a live prompt
	Kind      string
}

// serveProc is one running `mash serve`: a real endpoint. The test is its MCP client, as Claude Code would be.
type serveProc struct {
	Addr string
	cmd  *exec.Cmd
	in   io.WriteCloser

	mu      sync.Mutex
	nextID  int
	pending map[int]chan json.RawMessage
	Events  chan event // each channel notification: new mail and live prompts
	errBuf  bytes.Buffer
	done    chan struct{}
}

// startServe starts `mash serve` for addr on h and completes the MCP handshake.
func (h host) startServe(ctx context.Context, envv []string, mashBin, addr string, flags ...string) (*serveProc, error) {
	// The process outlives ctx's calls, so it is not tied to ctx: it is stopped by stop().
	args := append([]string{mashBin, "serve", "--endpoint", addr}, flags...)
	c := h.cmd(context.Background(), envv, args...)
	in, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	p := &serveProc{Addr: addr, cmd: c, in: in, pending: map[int]chan json.RawMessage{}, Events: make(chan event, 256), done: make(chan struct{})}
	c.Stderr = &lockedWriter{mu: &p.mu, b: &p.errBuf}
	if err := c.Start(); err != nil {
		return nil, err
	}
	recordCommand(h.show(envv, args...)+"   (kept running; pid "+fmt.Sprint(c.Process.Pid)+" on "+h.name+"'s ssh or here)", "started", 0)
	go p.read(out)
	init := map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "policye2e", "version": "1"}}
	if _, err := p.rpc(ctx, "initialize", init); err != nil {
		p.stop()
		return nil, fmt.Errorf("serve %s: initialize: %w", addr, err)
	}
	_ = p.write(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return p, nil
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (p *serveProc) write(v any) error {
	b, _ := json.Marshal(v)
	p.mu.Lock()
	defer p.mu.Unlock()
	_, err := p.in.Write(append(b, '\n'))
	return err
}

func (p *serveProc) read(r io.Reader) {
	defer close(p.done)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
			Params struct {
				Content string            `json:"content"`
				Meta    map[string]string `json:"meta"`
			} `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method == "notifications/claude/channel":
			select {
			case p.Events <- event{Text: m.Params.Content, RequestID: m.Params.Meta["request_id"], Kind: m.Params.Meta["kind"]}:
			default:
			}
		case m.Method != "" && len(m.ID) > 0: // a request of the server (ping): answer it
			_ = p.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(m.ID), "result": map[string]any{}})
		case len(m.ID) > 0:
			var id int
			if json.Unmarshal(m.ID, &id) != nil {
				continue
			}
			p.mu.Lock()
			ch := p.pending[id]
			delete(p.pending, id)
			p.mu.Unlock()
			if ch != nil {
				if len(m.Error) > 0 {
					ch <- m.Error
				} else {
					ch <- m.Result
				}
			}
		}
	}
}

func (p *serveProc) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	wait, _ := p.request(method, params) // after a failed write, wait reports that serve exited
	return wait(ctx)
}

// request writes one request and returns when the write has; wait then gives its answer. err is the write's.
func (p *serveProc) request(method string, params any) (wait func(context.Context) (json.RawMessage, error), err error) {
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	ch := make(chan json.RawMessage, 1)
	p.pending[id] = ch
	p.mu.Unlock()
	err = p.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return func(ctx context.Context) (json.RawMessage, error) {
		select {
		case r := <-ch:
			return r, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.done:
			return nil, fmt.Errorf("mash serve exited: %s", p.stderr())
		}
	}, err
}

func (p *serveProc) stderr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.errBuf.String()
}

// call calls one MCP tool and returns its text and whether it reported an error.
func (p *serveProc) call(ctx context.Context, tool string, args map[string]any) (text string, isErr bool, err error) {
	wait, _ := p.startCall(tool, args)
	return wait(ctx)
}

// startCall is call in two steps: it returns when the request has been written to serve, and wait then gives the
// result. err is the write's.
func (p *serveProc) startCall(tool string, args map[string]any) (wait func(context.Context) (string, bool, error), err error) {
	answer, err := p.request("tools/call", map[string]any{"name": tool, "arguments": args})
	return func(ctx context.Context) (string, bool, error) { return toolResult(answer(ctx)) }, err
}

// toolResult reads the answer to a tools/call.
func toolResult(raw json.RawMessage, err error) (string, bool, error) {
	if err != nil {
		return "", false, err
	}
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool   `json:"isError"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return string(raw), true, nil
	}
	var sb strings.Builder
	for _, c := range r.Content {
		sb.WriteString(c.Text)
	}
	if sb.Len() == 0 {
		sb.WriteString(r.Message)
	}
	return sb.String(), r.IsError || (sb.Len() == 0 && r.Message != ""), nil
}

// alive says whether the process has not exited.
func (p *serveProc) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// pid is the local pid (of mash serve, or of the ssh that carries it).
func (p *serveProc) pid() int { return p.cmd.Process.Pid }

// stop ends the process: closing its stdin ends mash serve; the recorded pid is signalled only if it does not.
func (p *serveProc) stop() {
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
	_ = p.cmd.Wait()
}

// ---- results of the tests, in the receipt ----

// record writes a PASS or FAIL line for t when it ends.
func record(t *testing.T) {
	t.Helper()
	note("\n## %s", t.Name())
	t.Cleanup(func() {
		if t.Failed() {
			note("\nFAIL: %s", t.Name())
		} else if t.Skipped() {
			note("\nSKIP: %s", t.Name())
		} else {
			note("\nPASS: %s", t.Name())
		}
	})
}

// step logs a line to the test and the receipt.
func step(t *testing.T, format string, a ...any) {
	t.Helper()
	s := fmt.Sprintf(format, a...)
	t.Log(scrub(s))
	note("- %s", s)
}
