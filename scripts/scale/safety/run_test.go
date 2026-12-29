package safety_test

// Real runs of the rig. They start containers, so they are skipped unless
// MASH_SCALE_RIG_BIN names a directory of static mash, mashctl and nats-server.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
	"github.com/bogworks/mash/scripts/scale/safety"
)

func config(t *testing.T) rig.Config {
	t.Helper()
	bin := os.Getenv("MASH_SCALE_RIG_BIN")
	if bin == "" {
		t.Skip("MASH_SCALE_RIG_BIN is not set: this test starts containers")
	}
	standIn := filepath.Join(t.TempDir(), "standin")
	if err := os.WriteFile(standIn, []byte("#!/bin/sh\ncat > /dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return rig.Config{Profile: record.Profile{Endpoints: 2, Machines: 2}, Dir: t.TempDir(), Log: t.Output(), CPUs: 0.5,
		Mash: filepath.Join(bin, "mash"), Mashctl: filepath.Join(bin, "mashctl"),
		NATSServer: filepath.Join(bin, "nats-server"), StandIn: standIn}
}

// REQ-006: with the operator's settings pointing at a listener, a run that
// sends mail connects there not once.
func TestRunNeverUsesTheOperatorsSettings(t *testing.T) {
	cfg := config(t)
	l, err := safety.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	env, err := safety.Poison(t.TempDir(), l.Addr())
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	err = rig.Run(ctx, cfg, func(ctx context.Context, r *rig.Rig) error {
		e := r.Endpoints()
		code, err := r.Exec(ctx, e[0].Machine, rig.Command{Args: []string{"mash", "send", e[1].Address, "scalemark-000001"},
			Env: r.EndpointEnv(e[0].Address)})
		if code != 0 && err == nil {
			err = errors.New("the send failed")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := l.Count(); n != 0 {
		t.Errorf("%d connections to the operator's server", n)
	}
}

// REQ-007, INV-002: a run interrupted midway leaves nothing it recorded, and
// a container it did not make goes on.
func TestInterruptedRunRemovesItsOwnOnly(t *testing.T) {
	cfg := config(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	by, err := safety.StartBystander(ctx, "podman", rig.DefaultImage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := by.Remove(context.Background()); err != nil {
			t.Errorf("remove the bystander %s: %v", by.ID, err)
		}
	})
	var made rig.State
	err = rig.Run(ctx, cfg, func(ctx context.Context, _ *rig.Rig) error {
		var err error
		if made, err = rig.ReadState(filepath.Join(cfg.Dir, rig.IDFile)); err != nil {
			return err
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("the signal did not end the context")
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error: %v", err)
	}
	if len(made.Resources) < 3 { // a network and at least two containers
		t.Fatalf("recorded: %+v", made.Resources)
	}
	for _, res := range made.Resources {
		// "exists" answers 0 for there, 1 for gone
		err := exec.Command("podman", string(res.Kind), "exists", res.ID).Run()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			t.Errorf("%s %s is still there or could not be asked: %v", res.Kind, res.Name, err)
		}
	}
	if on, err := by.Running(context.Background()); err != nil || !on {
		t.Errorf("the bystander: running %v, %v", on, err)
	}
}
