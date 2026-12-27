package main

import (
	"net"
	"os/exec"
	"syscall"
	"testing"
	"time"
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
