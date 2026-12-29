package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/screen"
)

func repo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=alice", "-c", "user.email=alice@example.com", "-c", "commit.gpgsign=false",
			"commit", "-q", "--allow-empty", "-m", "one"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	return dir
}

func TestNoStandInExits5(t *testing.T) {
	dir := repo(t)
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"HEAD"}, dir, &out, &errOut)
	logs, err := filepath.Glob(filepath.Join(dir, "scale-*.log"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs %v, %v", logs, err)
	}
	log, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if code != 5 || !strings.Contains(string(log), "there is no stand-in program") {
		t.Fatalf("code %d:\n%s%s", code, out.String(), errOut.String())
	}
	found, err := filepath.Glob(filepath.Join(dir, "scale-*.json"))
	if err != nil || len(found) != 1 {
		t.Fatalf("records %v, %v", found, err)
	}
	rec, err := record.ReadFile(found[0])
	if err != nil || rec.Result != record.CouldNotDecide {
		t.Fatalf("record %v, %v", rec.Result, err)
	}
}

func TestUsageAndBadCommit(t *testing.T) {
	dir := repo(t)
	for _, c := range []struct {
		args []string
		code int
	}{{nil, 2}, {[]string{"a", "b"}, 2}, {[]string{"no-such-commit"}, 5},
		{[]string{"--machines", "2", "HEAD"}, 2}, {[]string{"--no-such-flag"}, 2}} {
		var out, errOut bytes.Buffer
		if got := run(context.Background(), c.args, dir, &out, &errOut); got != c.code {
			t.Errorf("%v: code %d, want %d: %s", c.args, got, c.code, errOut.String())
		}
	}
}

func TestHelpListsExitCodes(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"--help"}, t.TempDir(), &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), screen.Help) || !strings.Contains(out.String(), "-endpoints") {
		t.Fatalf("code %d:\n%s%s", code, out.String(), errOut.String())
	}
}

// Ctrl-C before there is a commit to record is still a cancelled run.
func TestCancelledExits3(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errOut bytes.Buffer
	if code := run(ctx, []string{"HEAD"}, repo(t), &out, &errOut); code != 3 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
}

func TestExportIsOfTheCommit(t *testing.T) {
	dir := repo(t)
	if err := os.WriteFile(filepath.Join(dir, "uncommitted"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := export(context.Background(), dir, "HEAD", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(src, "uncommitted")); !os.IsNotExist(err) {
		t.Errorf("a file of the working tree was exported: %v", err)
	}
}
