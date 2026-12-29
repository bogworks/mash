package rig

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// tryEnv names a directory that holds static builds of mash, mashctl and nats-server. Unset, the try is skipped: it
// starts four containers.
const tryEnv = "MASH_SCALE_RIG_BIN"

// A stand-in for the stand-in: it writes a ledger file and then ticks until its standard input ends.
const tickScript = `#!/bin/sh
echo "$MASH_ENDPOINT $HOME" > /rig/ledger/"$MASH_ENDPOINT".txt
( while :; do echo tick; sleep 0.5; done ) &
ticker=$!
cat > /dev/null
kill "$ticker"
`

// TestTryContainers is the one real try: 3 endpoints on 3 machines.
func TestTryContainers(t *testing.T) {
	bin := os.Getenv(tryEnv)
	if bin == "" {
		t.Skip(tryEnv + " is not set: this test starts containers")
	}
	dir := t.TempDir()
	standIn := filepath.Join(t.TempDir(), "standin")
	if err := os.WriteFile(standIn, []byte(tickScript), 0o755); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	step := func(what string) { t.Logf("%6.1fs %s", time.Since(began).Seconds(), what) }
	cfg := Config{Profile: record.Profile{Endpoints: 3, Machines: 3}, Dir: dir, SampleEvery: time.Second, Log: testLog{step},
		Mash: filepath.Join(bin, "mash"), Mashctl: filepath.Join(bin, "mashctl"), NATSServer: filepath.Join(bin, "nats-server"), StandIn: standIn}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	var usage []Usage
	err := Run(ctx, cfg, func(ctx context.Context, r *Rig) error {
		step("ready")
		eps := r.Endpoints()
		send := func(from, to int, want bool) {
			var out strings.Builder
			cctx, done := context.WithTimeout(ctx, 40*time.Second)
			defer done()
			code, err := r.Exec(cctx, eps[from].Machine, Command{Args: []string{"mash", "send", eps[to].Address, "scalemark-000001"},
				Env: r.EndpointEnv(eps[from].Address), Stdout: &out, Stderr: &out})
			if (code == 0 && err == nil) != want {
				t.Errorf("send from machine %d: exit %d %v, want success %v: %s", eps[from].Machine, code, err, want, Redact(out.String()))
			}
			step("send from machine " + string(rune('0'+eps[from].Machine)) + ": " + strings.TrimSpace(Redact(out.String())))
		}
		send(0, 1, true)

		// A program that stays, on machine 3, with its output streamed.
		stdin, closeStdin := io.Pipe()
		outR, outW := io.Pipe()
		var ticks atomic.Int64
		go func() {
			for s := bufio.NewScanner(outR); s.Scan(); {
				ticks.Add(1)
			}
		}()
		ended := make(chan error, 1)
		go func() {
			code, err := r.Exec(ctx, 3, Command{Args: []string{StandInPath}, Env: r.EndpointEnv(eps[2].Address), Stdin: stdin, Stdout: outW})
			if code != 0 && err == nil {
				err = errors.New("the stand-in failed")
			}
			_ = outW.Close()
			ended <- err
		}()
		time.Sleep(2 * time.Second)

		if err := r.CutNetwork(ctx, 3); err != nil {
			return err
		}
		before := ticks.Load()
		send(2, 0, false)
		send(0, 1, true)
		if ticks.Load() <= before {
			t.Error("the program on the cut machine did not go on")
		}
		got := filepath.Join(dir, "ledger-m3")
		if err := r.Collect(ctx, 3, LedgerDir, got); err != nil {
			return err
		}
		if b, err := os.ReadFile(filepath.Join(got, eps[2].Address+".txt")); err != nil || strings.TrimSpace(string(b)) != eps[2].Address+" "+HomeDir {
			t.Errorf("collected from the cut machine: %q %v", b, err)
		}
		if err := r.RestoreNetwork(ctx, 3); err != nil {
			return err
		}
		restored := time.Now()
		if err := r.CheckReach(ctx); err != nil {
			return err
		}
		t.Logf("reached again %.1fs after the restore", time.Since(restored).Seconds())
		send(2, 0, true)

		if err := r.SilenceNetwork(ctx, 3); err != nil {
			return err
		}
		// Unlike a cut, the machine still has its interface.
		if code, err := r.Exec(ctx, 3, Command{Args: []string{"grep", "-qx", "1", "/sys/class/net/eth0/carrier"}}); code != 0 || err != nil {
			t.Errorf("the silenced machine's interface: exit %d %v", code, err)
		}
		send(2, 0, false)
		send(0, 1, true)
		if err := r.RestoreNetwork(ctx, 3); err != nil {
			return err
		}
		if err := r.CheckReach(ctx); err != nil {
			return err
		}
		send(2, 0, true)

		if err := r.StopServer(ctx); err != nil {
			return err
		}
		send(0, 1, false)
		if err := r.StartServer(ctx); err != nil {
			return err
		}
		send(0, 1, true)

		if err := closeStdin.Close(); err != nil {
			return err
		}
		select {
		case err := <-ended:
			if err != nil {
				t.Errorf("the program: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("the program did not end with its input")
		}
		r.Sample(ctx)
		usage = r.Usage()
		if err := r.SilenceNetwork(ctx, 2); err != nil { // the removal must work on a silenced machine
			return err
		}
		cancel() // and after the context has ended
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	step("removed")
	for _, u := range usage {
		t.Logf("%s: peak %d MiB, %.2f CPUs, %d killed for memory", u.Name, u.PeakMemory>>20, u.PeakCPUs, u.OOMKills)
	}
	if len(usage) != 4 {
		t.Errorf("%d containers were sampled", len(usage))
	}
	s, err := ReadState(filepath.Join(dir, IDFile))
	if err != nil || !s.Closed {
		t.Errorf("recorded ids: %+v %v", s, err)
	}
	for _, res := range s.Resources {
		code, err := execRunner{}.Run(context.Background(), Cmd{Argv: []string{"podman", string(res.Kind), "exists", res.ID}, Env: runtimeEnv(nil)})
		if code != 1 || err != nil {
			t.Errorf("%s %s is still there (%d %v)", res.Kind, res.Name, code, err)
		}
		t.Logf("made and removed: %s %s %s", res.Kind, res.Name, res.ID)
	}
	if fi, err := os.Stat(filepath.Join(dir, ServerLogFile)); err != nil || fi.Size() == 0 {
		t.Errorf("the server's log: %v", err)
	}
	if leaks, err := ScanFiles(dir); err != nil || leaks != nil {
		t.Errorf("leaks in what the run kept: %v %v", leaks, err)
	}
}

type testLog struct{ step func(string) }

func (l testLog) Write(p []byte) (int, error) {
	l.step(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
