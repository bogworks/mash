package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bogworks/mash/scripts/scale/drive"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/screen"
)

// repo makes a repository of one commit. A run in it finds 1 TiB of disk free, whatever this machine has.
func repo(t *testing.T) string {
	t.Helper()
	old := freeDisk
	t.Cleanup(func() { freeDisk = old })
	freeDisk = func(string) (uint64, error) { return 1 << 40, nil }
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

// atBuild calls do when a run says it is building, which is when its log is open.
type atBuild func()

func (do atBuild) Write(b []byte) (int, error) {
	if strings.HasPrefix(string(b), "Building ") {
		do()
	}
	return len(b), nil
}

func TestSecondRunLeavesTheFirstAlone(t *testing.T) {
	dir := repo(t)
	const line = "a line of the first run\n"
	var out bytes.Buffer
	run(context.Background(), []string{"HEAD"}, dir, &out, atBuild(func() {
		logs, err := filepath.Glob(filepath.Join(dir, "scale-*.log"))
		if err != nil || len(logs) != 1 {
			t.Fatalf("logs %v, %v", logs, err)
		}
		if err := os.WriteFile(logs[0], []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		var errOut bytes.Buffer
		if code := run(context.Background(), []string{"HEAD"}, dir, &out, &errOut); code != 5 {
			t.Errorf("the second run: code %d: %s", code, errOut.String())
		}
		if got, err := os.ReadFile(logs[0]); err != nil || string(got) != line {
			t.Errorf("the log of the first run is now %q, %v", got, err)
		}
		if records, err := filepath.Glob(filepath.Join(dir, "scale-*.json")); err != nil || len(records) != 0 {
			t.Errorf("the second run wrote %v, %v", records, err)
		}
	}))
	// The first run has ended: the next one replaces its files.
	var errOut bytes.Buffer
	run(context.Background(), []string{"HEAD"}, dir, &out, &errOut)
	if !strings.Contains(errOut.String(), "Building ") {
		t.Errorf("a later run did not start: %s", errOut.String())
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

func TestCPUs(t *testing.T) {
	dir := repo(t)
	for _, v := range []string{"0", "-1", "NaN", "Inf", "two", ""} {
		var out, errOut bytes.Buffer
		if got := run(context.Background(), []string{"--cpus", v, "HEAD"}, dir, &out, &errOut); got != 2 {
			t.Errorf("--cpus %q: code %d, want 2: %s", v, got, errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	// A good value gets past the flags: the commit is what is refused.
	if got := run(context.Background(), []string{"--cpus", "1.5", "no-such-commit"}, dir, &out, &errOut); got != 5 {
		t.Errorf("--cpus 1.5: code %d, want 5: %s", got, errOut.String())
	}
	run(context.Background(), []string{"--help"}, dir, &out, &errOut)
	for _, want := range []string{"[--cpus n]", "-cpus float", "(default 2)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help has no %q:\n%s", want, out.String())
		}
	}
	if got := (programs{}).rig(record.Standard(), 1.5).CPUs; got != 1.5 {
		t.Errorf("rig cap %v, want 1.5", got)
	}
}

func TestErrorsFit80Columns(t *testing.T) {
	dir := repo(t)
	long := strings.Repeat("x", 200)
	for _, args := range [][]string{
		{long}, {"--cpus", long, "HEAD"}, {"--" + long}, {"--endpoints", "1", "HEAD"},
	} {
		var out, errOut bytes.Buffer
		run(context.Background(), args, dir, &out, &errOut)
		if !strings.HasPrefix(errOut.String(), "error:") {
			t.Errorf("%.20q: no error:\n%s", args, errOut.String())
		}
		for _, line := range strings.Split(errOut.String(), "\n") {
			if n := utf8.RuneCountInString(line); n > 80 {
				t.Errorf("%.20q: %d columns: %s", args, n, line)
			}
		}
	}
}

func TestBatchSize(t *testing.T) {
	for _, c := range []struct {
		processors, machines int
		cpus                 float64
		want                 int
	}{{4, 3, 2, 32}, {64, 3, 2, 48}, {64, 3, 0.5, 12}, {4, 3, 0.01, 1}, {64, 3, 0.3, 8}} {
		if got := batchSize(c.processors, c.machines, c.cpus); got != c.want {
			t.Errorf("%d processors, %d machines of %v: %d, want %d", c.processors, c.machines, c.cpus, got, c.want)
		}
	}
}

func TestCheckDisk(t *testing.T) {
	const need = 4 << 30 // 3 GiB and 2 MiB for each of 512
	if err := checkDisk(need, 512); err != nil {
		t.Error(err)
	}
	err := checkDisk(need-1, 512)
	if err == nil || !strings.Contains(err.Error(), "needs 4096 MiB, 4095 MiB are free") {
		t.Errorf("one byte short: %v", err)
	}
}

func TestLimitsAreSaid(t *testing.T) {
	const want = "Limits: 25 min for all sessions to start, 80 min for the whole run."
	if got := limitsLine(drive.Limits(500)); got != want {
		t.Errorf("limits for 500: %q", got)
	}
}

func TestWrap(t *testing.T) {
	a, b := strings.Repeat("a", 50), strings.Repeat("é", 100)
	for in, want := range map[string]string{
		"short  line\nnext":     "short  line\nnext",
		a + " " + a:             a + "\n" + a,
		"x " + b:                "x\n" + b[:160] + "\n" + b[160:],
		strings.Repeat("y", 80): strings.Repeat("y", 80),
	} {
		if got := wrap(in); got != want {
			t.Errorf("wrap(%q) = %q, want %q", in, got, want)
		}
	}
}
