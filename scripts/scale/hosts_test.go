package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
)

func TestSecondHostUsage(t *testing.T) {
	dir := repo(t)
	for _, args := range [][]string{
		{"--second-host", "second", "HEAD"},
		{"--publish", "192.0.2.10:14222", "HEAD"},
		{"--second-host", "second", "--publish", "192.0.2.10:14222", "--machines", "2", "HEAD"},
		{"--second-host", "-x", "--publish", "192.0.2.10:14222", "HEAD"},
		{"--second-host", "second", "--publish", "127.0.0.1:14222", "HEAD"},
		{"--second-host", "second", "--publish", "192.0.2.10", "HEAD"},
	} {
		var out, errOut bytes.Buffer
		code := run(context.Background(), args, dir, &out, &errOut)
		text := errOut.String()
		if code != 2 || !strings.HasPrefix(text, "error: --") || !strings.Contains(text, "usage: ") ||
			strings.Contains(text, "Building") {
			t.Errorf("%v: code %d:\n%s", args, code, text)
		}
		for _, line := range strings.Split(text, "\n") {
			if utf8.RuneCountInString(line) > 80 {
				t.Errorf("%v: over 80 columns: %s", args, line)
			}
		}
	}
	if left, err := filepath.Glob(filepath.Join(dir, "scale-*")); err != nil || len(left) != 0 {
		t.Errorf("files of a run: %v, %v", left, err)
	}
	var out, errOut bytes.Buffer
	run(context.Background(), []string{"--help"}, dir, &out, &errOut)
	for _, want := range []string{
		"[--second-host destination --publish ip:port]", "-second-host string", "-publish string",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help has no %q:\n%s", want, out.String())
		}
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if utf8.RuneCountInString(line) > 80 {
			t.Errorf("over 80 columns: %s", line)
		}
	}
}

func TestOneMachineOnTheSecondHost(t *testing.T) {
	for _, machines := range []int{3, 5} {
		p := record.Standard()
		p.Machines = machines
		cfg := onSecondHost(programs{}.rig(p, 2), &rig.Link{Name: "second", Socket: "/tmp/s"}, "192.0.2.10:14222")
		planned, err := plan.New(p)
		if err != nil {
			t.Fatal(err)
		}
		want := []rig.RemoteHost{{Name: "second", Socket: "/tmp/s", Machines: []int{machines - 1}}}
		if cfg.Publish != "192.0.2.10:14222" || !reflect.DeepEqual(cfg.Remote, want) || machines-1 == planned.CutMachine {
			t.Errorf("%d machines: %q %+v, cut %d", machines, cfg.Publish, cfg.Remote, planned.CutMachine)
		}
	}
}

// fakeSSH puts a shell script first on PATH as ssh, and one as podman that answers once pidFile is written.
func fakeSSH(t *testing.T, script, pidFile string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"ssh": script, "podman": "exec test -s " + pidFile} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

var twoHosts = []string{"--second-host", "alice@second", "--publish", "192.0.2.10:14222", "HEAD"}

func TestNoConnectionExits5(t *testing.T) {
	dir := repo(t)
	fakeSSH(t, "echo 'no route to host' >&2; exit 255", "/dev/null")
	var out, errOut bytes.Buffer
	code := run(context.Background(), twoHosts, dir, &out, &errOut)
	if code != 5 || strings.Contains(errOut.String(), "Building") ||
		!strings.Contains(errOut.String(), "(containers on 2 hosts)") ||
		!strings.Contains(errOut.String(), "error: no connection to the second host at ") {
		t.Fatalf("code %d:\n%s%s", code, out.String(), errOut.String())
	}
	logs, err := filepath.Glob(filepath.Join(dir, "scale-*.log"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs %v, %v", logs, err)
	}
	log, err := os.ReadFile(logs[0])
	if err != nil || !strings.Contains(string(log), "ssh to second failed") ||
		!strings.Contains(string(log), "no route to host") {
		t.Errorf("log: %s, %v", log, err)
	}
	found, err := filepath.Glob(filepath.Join(dir, "scale-*.json"))
	if err != nil || len(found) != 1 {
		t.Fatalf("records %v, %v", found, err)
	}
	if rec, err := record.ReadFile(found[0]); err != nil || rec.Result != record.CouldNotDecide {
		t.Errorf("record %v, %v", rec.Result, err)
	}
}

// The link is made before the build, and ended when the run ends over something else: here there is no stand-in.
func TestLinkClosedWhenTheBuildFails(t *testing.T) {
	dir := repo(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	fakeSSH(t, `for a; do [ "$a" = -N ] && { echo $$ > `+pidFile+`; exec sleep 60; }; done
echo '/run/user/1000/podman/podman.sock|true|amd64'`, pidFile)
	tmp, err := os.MkdirTemp("", "t") // short: a socket's path has a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("TMPDIR", tmp)
	var out, errOut bytes.Buffer
	var during []string
	code := run(context.Background(), twoHosts, dir, &out, atBuild(func() {
		during, _ = filepath.Glob(filepath.Join(tmp, "ms-*"))
	}))
	if code != 5 || len(during) != 1 {
		t.Fatalf("code %d, sockets' directories at the build %v: %s", code, during, errOut.String())
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("ssh %d is still there: %v", pid, err)
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("left: %v, %v", left, err)
	}
}
