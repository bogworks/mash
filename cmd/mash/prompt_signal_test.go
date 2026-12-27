package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os/exec"
	"strings"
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
