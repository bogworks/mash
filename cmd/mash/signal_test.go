package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
)

// A killed session (Claude Code exiting, a closed terminal) must release its
// lease at once, not leave the name blocked until the lease expires.
func TestServeReleasesLeaseOnSignal(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "mash")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			w := newWorld(t, "a")
			cmd := exec.Command(bin, "serve")
			for k, v := range w.env["a"] {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			stdin, _ := cmd.StdinPipe()
			stdout, _ := cmd.StdoutPipe()
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// a failed check below must not leave serve running: end it, once, on every path (#2163)
			t.Cleanup(func() { stdin.Close(); _ = cmd.Process.Kill() }) // a no-op once serve has exited and been waited for
			_, _ = io.WriteString(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`+"\n")

			js, _ := jetstream.New(w.e.Conn(t, w.e.AdminCreds))
			kv, err := js.KeyValue(context.Background(), store.LeaseBucket)
			if err != nil {
				t.Fatal(err)
			}
			held := func() bool {
				_, err := kv.Get(context.Background(), tAddr("a").Flat())
				return err == nil
			}
			deadline := time.Now().Add(10 * time.Second)
			for !held() {
				if time.Now().After(deadline) {
					t.Fatal("serve never took the lease")
				}
				time.Sleep(50 * time.Millisecond)
			}
			// The key is visible while serve's lease write may still be in flight: a signal then cancels the open after
			// the server stored the lease, so the open fails and nothing releases it. serve answers initialize only once
			// the endpoint is open and running, so wait for that reply before signalling.
			replied := make(chan struct{})
			go func() {
				_, _ = bufio.NewReader(stdout).ReadString('\n')
				close(replied)
				_, _ = io.Copy(io.Discard, stdout)
			}()
			select {
			case <-replied:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("serve never answered initialize")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("serve did not exit on signal")
			}
			if held() {
				t.Fatal("lease still held after a clean signal exit")
			}
			_, err = kv.Get(context.Background(), tAddr("a").Flat())
			if !errors.Is(err, jetstream.ErrKeyNotFound) && !errors.Is(err, jetstream.ErrKeyDeleted) {
				t.Fatalf("lease lookup: %v", err)
			}
		})
	}
}
