// Command scale runs the scale test of one commit: it builds mash and mashctl from the commit, plays 100 sessions on
// three container machines through six scenarios, and writes a record. scripts/scale-test runs it from the
// repository's root, where the record (scale-<commit>.json), the log and the run's directory are written.
//
// Exit 0 pass, 1 fail, 2 wrong usage, 3 cancelled, 5 could not decide.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/bogworks/mash/internal/release"
	"github.com/bogworks/mash/scripts/scale/drive"
	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
	"github.com/bogworks/mash/scripts/scale/screen"
)

// standInDir is the stand-in program's source. It is part of the test, so it is built from this checkout, not from the
// commit under test.
const standInDir = "scripts/scale/standin"

// defaultCPUs is the CPU cap of each container when --cpus is not given: the rig's own default.
const defaultCPUs = 2

// columns is the widest line of an error message.
const columns = 80

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code := run(ctx, os.Args[1:], ".", os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run is main with its directory and writers given. root is the repository's root.
func run(ctx context.Context, args []string, root string, stdout, stderr io.Writer) int {
	p := record.Standard()
	fs := flag.NewFlagSet("scale-test", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // errors are printed below, wrapped
	fs.IntVar(&p.Endpoints, "endpoints", p.Endpoints, "how many test mailboxes")
	fs.IntVar(&p.Machines, "machines", p.Machines, "how many container machines")
	cpus := fs.Float64("cpus", defaultCPUs, "the CPU cap of each container")
	second := fs.String("second-host", "", "an ssh destination that runs one machine")
	publish := fs.String("publish", "", "this host's ip:port for the server, for both hosts")
	fs.Usage = func() {} // printed below, once
	usage := func(w io.Writer) {
		_, _ = fmt.Fprintln(w, "usage: scripts/scale-test [--endpoints n] [--machines n] [--cpus n]\n"+
			"       [--second-host destination --publish ip:port] <commit>")
		fs.SetOutput(w)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		usage(stdout)
		_, _ = fmt.Fprint(stdout, "\n"+screen.Help)
		return 0
	} else if err != nil {
		printError(stderr, err)
		usage(stderr)
		return 2
	}
	if fs.NArg() != 1 {
		usage(stderr)
		return 2
	}
	// NaN fails every comparison, so it is refused by the first one.
	if !(*cpus > 0) || math.IsInf(*cpus, 1) {
		printError(stderr, fmt.Errorf("--cpus must be a number above 0, not %v", *cpus))
		usage(stderr)
		return 2
	}
	if err := checkSecondHost(*second, *publish, p.Machines); err != nil {
		printError(stderr, err)
		usage(stderr)
		return 2
	}
	// A size that cannot be planned is found before anything is built.
	if _, err := plan.New(p); err != nil {
		printError(stderr, err)
		return 2
	}
	// broke ends a run that stops before there is anything to record.
	broke := func(err error) int {
		printError(stderr, err)
		if errors.Is(ctx.Err(), context.Canceled) {
			return drive.Cancelled
		}
		return record.CouldNotDecide.ExitCode()
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return broke(err)
	}
	commit, err := resolve(ctx, root, fs.Arg(0))
	if err != nil {
		return broke(err)
	}
	// Before anything is written: a run that would fill the disk is refused.
	free, err := freeDisk(root)
	if err != nil {
		return broke(fmt.Errorf("the free disk of %s: %w", root, err))
	}
	if err := checkDisk(free, p.Endpoints); err != nil {
		return broke(err)
	}
	startUp, wholeRun := drive.Limits(p.Endpoints)
	ctx, cancel := context.WithTimeoutCause(ctx, wholeRun, fmt.Errorf("the run took longer than %v", wholeRun))
	defer cancel()

	_, logName, _ := drive.Names(commit)
	log, err := openLog(filepath.Join(root, logName))
	if err != nil {
		return broke(err)
	}
	defer func() { _ = log.Close() }()
	tmp, err := os.MkdirTemp("", "scale-test-")
	if err != nil {
		return broke(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	limits := limitsLine(startUp, wholeRun)
	_, _ = fmt.Fprintln(stderr, limits)
	_, _ = fmt.Fprintln(log, limits)

	o := drive.Options{Commit: commit, Profile: p, Out: root, Stdout: stdout, Stderr: stderr, Live: terminal(stderr),
		Batch: batchSize(runtime.NumCPU(), p.Machines, *cpus)}
	// Connected before the build, so that a host that cannot be used is heard of at once.
	var link *rig.Link
	var cause error
	if *second != "" {
		o.Hosts = 2
		if link, err = rig.Connect(ctx, *second, log); err != nil {
			cause = drive.StoppedBy("no connection to the second host", err)
		} else {
			// Closed when drive.Run has returned, by which time the rig has removed what it made there.
			defer func() { _ = link.Close() }()
			o.Lost, o.Second = link.Lost(), link.Name
		}
	}
	var built programs
	if cause == nil {
		_, _ = fmt.Fprintf(stderr, "Building the programs of %.7s.\n", commit)
		built, cause = build(ctx, root, commit, tmp, log)
		o.Binaries = built.sums
	}
	if cause == nil {
		cfg := built.rig(p, *cpus)
		if link != nil {
			cfg = onSecondHost(cfg, link, *publish)
		}
		o.Stage = drive.RigStage(cfg, built.plugin, log)
	}
	return drive.Run(ctx, o, log, cause)
}

// freeDisk says how many bytes are free to write in dir. Tests give their own.
var freeDisk = func(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// limitsLine says which limits hold for the run.
func limitsLine(startUp, whole time.Duration) string {
	return fmt.Sprintf("Limits: %.3g min for all sessions to start, %.3g min for the whole run.",
		startUp.Minutes(), whole.Minutes())
}

// batchSize is how many sessions are started together: 8 for each processor the containers can use.
func batchSize(processors, machines int, cpus float64) int {
	return max(1, int(math.Ceil(8*min(float64(processors), float64(machines)*cpus))))
}

// checkDisk refuses a run with less than 3 GiB and 2 MiB for each endpoint free where it writes.
func checkDisk(free uint64, endpoints int) error {
	need := 3<<30 + uint64(endpoints)<<21
	if free < need {
		return fmt.Errorf("too little free disk: the run needs %d MiB, %d MiB are free", need>>20, free>>20)
	}
	return nil
}

// checkSecondHost says what is wrong with --second-host and --publish, of which both or neither are given.
func checkSecondHost(second, publish string, machines int) error {
	switch {
	case second == "" && publish == "":
		return nil
	case second == "" || publish == "":
		return errors.New("--second-host and --publish need each other")
	case strings.HasPrefix(second, "-"):
		return errors.New("--second-host needs an ssh destination")
	case machines < 3:
		return errors.New("--second-host needs --machines of 3 or more")
	case rig.CheckPublish(publish) != nil:
		return errors.New("--publish needs an IP address of this host and a port, as 192.0.2.10:4222")
	}
	return nil
}

// onSecondHost puts one machine on the linked host: the one before the last. The last is the machine whose network is
// cut, which can be done on this host only.
func onSecondHost(cfg rig.Config, link *rig.Link, publish string) rig.Config {
	cfg.Publish = publish
	cfg.Remote = []rig.RemoteHost{{Name: link.Name, Socket: link.Socket, Machines: []int{cfg.Profile.Machines - 1}}}
	return cfg
}

// openLog opens a run's log, empty, and locks it until it is closed. The lock is what a run of the same names meets
// before it has changed anything, so it is taken before the file is emptied.
func openLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		err = fmt.Errorf("another run may be using %s: locking it: %w", path, err)
	} else {
		err = f.Truncate(0)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// printError writes err as lines of at most columns characters.
func printError(w io.Writer, err error) {
	_, _ = fmt.Fprintln(w, wrap("error: "+err.Error()))
}

// wrap breaks every line of s that is wider than columns at its spaces. A word wider than a line, such as a long path,
// is cut.
func wrap(s string) string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(s, "\t", "    "), "\n") {
		if utf8.RuneCountInString(line) <= columns {
			out = append(out, line)
			continue
		}
		var cur []rune
		for _, word := range strings.Fields(line) {
			next := []rune(word)
			if len(cur) > 0 && len(cur)+1+len(next) <= columns {
				cur = append(append(cur, ' '), next...)
				continue
			}
			if len(cur) > 0 {
				out = append(out, string(cur))
			}
			for len(next) > columns {
				out, next = append(out, string(next[:columns])), next[columns:]
			}
			cur = next
		}
		out = append(out, string(cur))
	}
	return strings.Join(out, "\n")
}

// terminal says whether a row written to w can be rewritten.
func terminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func git(ctx context.Context, root string, args ...string) (string, error) {
	var errOut strings.Builder
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errOut.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func resolve(ctx context.Context, root, name string) (string, error) {
	id, err := git(ctx, root, "rev-parse", "--verify", "--end-of-options", name+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%q is not a commit here: %w", name, err)
	}
	return id, nil
}

// export writes the commit's files, and nothing of the working tree, to dir.
func export(ctx context.Context, root, commit, tmp string) (string, error) {
	tar, src := filepath.Join(tmp, "src.tar"), filepath.Join(tmp, "src")
	if _, err := git(ctx, root, "archive", "--format=tar", "-o", tar, commit); err != nil {
		return "", err
	}
	if err := os.Mkdir(src, 0o755); err != nil {
		return "", err
	}
	if out, err := exec.CommandContext(ctx, "tar", "-xf", tar, "-C", src).CombinedOutput(); err != nil {
		return "", fmt.Errorf("tar: %w: %s", err, out)
	}
	return src, nil
}

// version is the version the commit's release build stamps: its plugin's.
func version(src string) (string, error) {
	b, err := os.ReadFile(filepath.Join(src, "plugin", ".claude-plugin", "plugin.json"))
	if err != nil {
		return "", err
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(b, &v); err != nil || v.Version == "" {
		return "", errors.New("the commit's plugin.json names no version")
	}
	return v.Version, nil
}

type programs struct {
	mash, mashctl, natsServer, standIn, plugin string
	sums                                       map[string]string // of mash and mashctl
}

func (b programs) rig(p record.Profile, cpus float64) rig.Config {
	return rig.Config{Profile: p, CPUs: cpus, Mash: b.mash, Mashctl: b.mashctl, NATSServer: b.natsServer, StandIn: b.standIn}
}

// build makes the four programs in tmp, all for linux/amd64 and with the normal build cache.
func build(ctx context.Context, root, commit, tmp string, log io.Writer) (programs, error) {
	b := programs{sums: map[string]string{}}
	if _, err := os.Stat(filepath.Join(root, standInDir)); err != nil {
		return b, fmt.Errorf("there is no stand-in program (%s)", standInDir)
	}
	src, err := export(ctx, root, commit, tmp)
	if err != nil {
		return b, fmt.Errorf("exporting the commit: %w", err)
	}
	b.plugin = filepath.Join(src, "plugin")
	v, err := version(src)
	if err != nil {
		return b, err
	}
	bin := filepath.Join(tmp, "bin")
	b.mash, b.mashctl = filepath.Join(bin, "mash"), filepath.Join(bin, "mashctl")
	b.natsServer, b.standIn = filepath.Join(bin, "nats-server"), filepath.Join(bin, "standin")
	for name, out := range map[string]string{"mash": b.mash, "mashctl": b.mashctl} {
		_, _ = fmt.Fprintf(log, "building %s %s of %s\n", name, v, commit)
		sum, err := release.BuildCmd(ctx, src, out, "linux", "amd64", v, commit, name)
		if err != nil {
			_, _ = fmt.Fprintln(log, rig.Redact(err.Error()))
			return b, fmt.Errorf("%s did not build", name)
		}
		b.sums[name] = sum
	}
	for _, x := range []struct{ dir, pkg, out string }{
		{src, "github.com/nats-io/nats-server/v2", b.natsServer}, // the version the commit's go.mod pins
		{root, "./" + standInDir, b.standIn},
	} {
		_, _ = fmt.Fprintf(log, "building %s\n", filepath.Base(x.out))
		cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", x.out, x.pkg)
		cmd.Dir = x.dir
		cmd.Env = release.BuildEnv(os.Environ(), "linux", "amd64")
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Run(); err != nil {
			return b, fmt.Errorf("%s did not build", filepath.Base(x.out))
		}
	}
	return b, nil
}
