package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/micro"

	"github.com/bogworks/mash/internal/config"
)

// signalStop is how long a signalled mash prompt may take to end: far under its own time limits.
const signalStop = 5 * time.Second

// signalPrompt runs the binary's mash prompt as b, signals it once waiting returns, and returns how it ended.
func signalPrompt(t *testing.T, env map[string]string, sig syscall.Signal, waiting func()) ran {
	t.Helper()
	heedSignals(t)
	cmd := exec.Command(mashBinary(t), "prompt", tTo("a"), "hello")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr outBuf
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	waiting()
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(signalStop):
		t.Fatalf("mash prompt still runs %s after %s", signalStop, sig)
	}
	return ran{code: cmd.ProcessState.ExitCode(), out: stdout.String(), errs: withoutPlainWarning(stderr.String())}
}

// heedSignals has the commands this test starts begin with the default handling of a hang-up and Ctrl-C, also where the
// test itself was started with them ignored.
func heedSignals(t *testing.T) {
	t.Helper()
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGHUP, syscall.SIGINT)
	t.Cleanup(func() { signal.Stop(c) })
}

// ignoring is the binary's mash with sig ignored from its start, as nohup and a shell's background job start it.
func ignoring(t *testing.T, sig string, env map[string]string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sh", append([]string{"-c", "trap '' " + sig + `; exec "$0" "$@"`, mashBinary(t)}, args...)...)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return cmd
}

// started starts cmd and returns a channel that is closed when it has ended.
func started(t *testing.T, cmd *exec.Cmd) <-chan struct{} {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	return exited
}

// staysUp sends sig to cmd and fails if that ends it.
func staysUp(t *testing.T, cmd *exec.Cmd, exited <-chan struct{}, sig syscall.Signal) {
	t.Helper()
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
		t.Fatalf("%s ended it", sig)
	case <-time.After(500 * time.Millisecond):
	}
}

// A hang-up or Ctrl-C signal that was ignored when mash prompt started stays ignored, the first time and the second, and
// the answer still arrives.
func TestPromptKeepsAnIgnoredSignalIgnored(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	for name, sig := range map[string]syscall.Signal{"HUP": syscall.SIGHUP, "INT": syscall.SIGINT} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "a", "b")
			s := startServe(t, w.env["a"])
			s.initialize(t)
			s.tools(t)
			for end := time.Now().Add(testWait); ; time.Sleep(100 * time.Millisecond) {
				if out, _ := w.cli(t, "b", "who"); whoShows(out, tTo("a"), "online") {
					break
				}
				if time.Now().After(end) {
					t.Fatal("a never came online")
				}
			}
			// a global option before the command: it is still mash prompt
			cmd := ignoring(t, name, w.env["b"], "--endpoint", tTo("b"), "prompt", tTo("a"), "hello")
			var stdout, stderr outBuf
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			exited := started(t, cmd)
			meta := s.await(t, testWait, isChannel)["params"].(map[string]any)["meta"].(map[string]any)
			staysUp(t, cmd, exited, sig)
			staysUp(t, cmd, exited, sig)
			if r := s.call(t, 80, "reply", `{"request_id":"`+meta["request_id"].(string)+`","text":"noon"}`); r["isError"] == true {
				t.Fatalf("the answer: %v", r)
			}
			select {
			case <-exited:
			case <-time.After(testWait):
				t.Fatal("the prompt did not end")
			}
			if code, errs := cmd.ProcessState.ExitCode(), withoutPlainWarning(stderr.String()); code != 0 || stdout.String() != "noon\n" {
				t.Errorf("exit %d, stdout %q, stderr %q", code, stdout.String(), errs)
			}
		})
	}
}

// An ignored hang-up stays ignored after another signal has given the caught ones their default handling back.
func TestPromptKeepsAnIgnoredSignalIgnoredAfterAnother(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	w := newWorld(t, "alpha", "beta")
	answeringPeer(t, w, "beta", endlessAnswer)
	cmd := ignoring(t, "HUP", w.env["alpha"], "prompt", tTo("beta"), "hello")
	exited := heldUp(t, cmd)
	staysUp(t, cmd, exited, syscall.SIGHUP)
	staysUp(t, cmd, exited, syscall.SIGTERM) // the first signal that is caught: the output holds the command up
	staysUp(t, cmd, exited, syscall.SIGHUP)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(signalStop):
		t.Fatal("mash prompt still runs after a second SIGTERM")
	}
}

// What mash serve does with a signal does not depend on how it was started: it ends on a hang-up it was started to
// ignore.
func TestServeStopsOnAnIgnoredHangUp(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	w := newWorld(t, "a", "b")
	cmd := ignoring(t, "HUP", w.env["a"], "serve")
	in, err := cmd.StdinPipe() // open: serve does not end for want of input
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close() })
	exited := started(t, cmd)
	for _, msg := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`} {
		if _, err := io.WriteString(in, msg+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	for end := time.Now().Add(testWait); ; time.Sleep(100 * time.Millisecond) {
		if out, _ := w.cli(t, "b", "who"); whoShows(out, tTo("a"), "online") {
			break
		}
		if time.Now().After(end) {
			t.Fatal("a never came online")
		}
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(testWait):
		t.Fatal("serve still runs after SIGHUP")
	}
}

// Ctrl-C and SIGTERM end a waiting mash prompt at once (#3242), in the words of the specification.
func TestPromptStopsOnSignalAfterSending(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	want := specCases(t, "prompt")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			w := newWorld(t, "a", "b")
			s := startServe(t, w.env["a"])
			s.initialize(t)
			s.tools(t)
			for end := time.Now().Add(testWait); ; time.Sleep(100 * time.Millisecond) {
				if out, _ := w.cli(t, "b", "who"); whoShows(out, tTo("a"), "online") {
					break
				}
				if time.Now().After(end) {
					t.Fatal("a never came online")
				}
			}
			r := signalPrompt(t, w.env["b"], sig, func() { s.await(t, testWait, isChannel) })
			want["Interrupted after the prompt was sent"].check(t, r)
		})
	}
}

// Interrupted while it still connects, nothing was sent, and it does not say the other side may work on it.
func TestPromptStopsOnSignalBeforeSending(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	want := specCases(t, "prompt")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			w := newWorld(t, "a", "b")
			// a server that accepts and never speaks: the command waits to connect
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { l.Close() })
			w.env["b"]["MASH_SERVER"] = "nats://" + l.Addr().String()
			r := signalPrompt(t, w.env["b"], sig, func() {
				_ = l.(*net.TCPListener).SetDeadline(time.Now().Add(testWait))
				c, err := l.Accept()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
			})
			want["Interrupted before the prompt was sent"].check(t, r)
		})
	}
}

// Interrupted while it looks for the recipient, it ends at once, not at the end of the discovery window, and publishes
// nothing.
func TestPromptStopsOnSignalDuringDiscovery(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	want := specCases(t, "prompt")
	w := newWorld(t, "a", "b")
	peer := w.e.Conn(t, w.e.AdminCreds)
	// a subscriber that never answers: discovery waits out its window
	asked, err := peer.SubscribeSync("$SRV.INFO.agents")
	if err != nil {
		t.Fatal(err)
	}
	prompts, err := peer.SubscribeSync(mustSubj(tAddr("a")).Prompt)
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.Flush(); err != nil {
		t.Fatal(err)
	}
	var signalled time.Time
	r := signalPrompt(t, w.env["b"], syscall.SIGINT, func() {
		if _, err := asked.NextMsg(testWait); err != nil {
			t.Fatal(err)
		}
		signalled = time.Now()
	})
	// The window is 2 s from the request the signal followed.
	if took := time.Since(signalled); took > 1500*time.Millisecond {
		t.Errorf("ended %s after the signal", took)
	}
	want["Interrupted before the prompt was sent"].check(t, r)
	if err := peer.Flush(); err != nil {
		t.Fatal(err)
	}
	if n, _, err := prompts.Pending(); err != nil || n != 0 {
		t.Errorf("%d prompts published (%v)", n, err)
	}
}

// closedBySignal is a standard output that is closed as the signal comes.
type closedBySignal struct{ signal context.CancelFunc }

func (c closedBySignal) Write([]byte) (int, error) {
	c.signal()
	return 0, io.ErrClosedPipe
}

// A signal that comes with a failure after the publish does not turn it into "not sent": the error itself is said.
func TestPromptSignalWithAFailureAfterSendingDoesNotSayNotSent(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	answeringPeer(t, w, "beta", func(target *nats.Conn, r micro.Request) {
		_ = target.Publish(r.Reply(), []byte(`{"type":"response","data":"an answer"}`))
	})
	env := envFrom(w.env["alpha"])
	cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	sig, signal := context.WithCancel(context.Background())
	defer signal()
	var stderr bytes.Buffer
	code := cli(sig, cfg, []string{"prompt", tTo("beta"), "hello"}, strings.NewReader(""), closedBySignal{signal}, &stderr)
	if want := "error: " + io.ErrClosedPipe.Error() + "\n"; code != 1 || withoutPlainWarning(stderr.String()) != want {
		t.Errorf("exit %d, stderr %q, want %q", code, stderr.String(), want)
	}
}

// Once a signal has come, the next one is not caught: it ends a mash prompt that the first did not, here one whose
// standard output takes nothing more.
func TestPromptSecondSignalEndsTheProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			w := newWorld(t, "alpha", "beta")
			// more than a pipe holds, and no end
			answeringPeer(t, w, "beta", func(target *nats.Conn, r micro.Request) {
				_ = target.Publish(r.Reply(), []byte(`{"type":"response","data":"`+strings.Repeat("x", 512<<10)+`"}`))
			})
			cmd := exec.Command(mashBinary(t), "prompt", tTo("beta"), "hello")
			for k, v := range w.env["alpha"] {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
			_, readErr := io.ReadFull(stdout, make([]byte, 1)) // the answer is being written; no more is read
			go func() { _, _ = cmd.Process.Wait(); close(exited) }()
			if readErr != nil {
				t.Fatal(readErr)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			select {
			case <-exited:
				t.Fatal("the first signal ended it: the test no longer holds the command up")
			case <-time.After(500 * time.Millisecond):
			}
			for end := time.After(signalStop); ; {
				_ = cmd.Process.Signal(sig)
				select {
				case <-exited:
					return
				case <-end:
					t.Fatalf("mash prompt still runs after a second %s", sig)
				case <-time.After(100 * time.Millisecond):
				}
			}
		})
	}
}

// endlessAnswer answers a prompt with more than a pipe holds, and no end.
func endlessAnswer(target *nats.Conn, r micro.Request) {
	_ = target.Publish(r.Reply(), []byte(`{"type":"response","data":"`+strings.Repeat("x", 512<<10)+`"}`))
}

// heldUp starts cmd with a standard output of which one byte is read and no more, so that the answer holds it up, and
// returns a channel that is closed when it has ended.
func heldUp(t *testing.T, cmd *exec.Cmd) <-chan struct{} {
	t.Helper()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	_, readErr := io.ReadFull(stdout, make([]byte, 1))
	go func() { _, _ = cmd.Process.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	if readErr != nil {
		t.Fatal(readErr)
	}
	return exited
}

// lateSignal is a signal that has come by the time the command looks, and that ends none of its waits: what the peer
// or the connection did is what the command meets.
type lateSignal struct {
	context.Context
	came  atomic.Bool
	never chan struct{}
}

func newLateSignal() *lateSignal {
	return &lateSignal{Context: context.Background(), never: make(chan struct{})}
}

func (s *lateSignal) Done() <-chan struct{} { return s.never }

func (s *lateSignal) Err() error {
	if s.came.Load() {
		return context.Canceled
	}
	return nil
}

// A peer's refusal keeps its own words when the signal is already there.
func TestPromptRefusalKeepsItsTextUnderASignal(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	sig := newLateSignal()
	answeringPeer(t, w, "beta", func(target *nats.Conn, r micro.Request) {
		sig.came.Store(true)
		em := nats.NewMsg(r.Reply())
		em.Header.Set("Nats-Service-Error-Code", "400")
		em.Header.Set("Nats-Service-Error", "malformed Agent-Sender header")
		_ = target.PublishMsg(em)
	})
	env := envFrom(w.env["alpha"])
	cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := cli(sig, cfg, []string{"prompt", tTo("beta"), "hello"}, strings.NewReader(""), &stdout, &stderr)
	specCases(t, "prompt")["A prompt a peer refuses"].check(t,
		ran{code: code, out: stdout.String(), errs: withoutPlainWarning(stderr.String())})
}
