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
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/bogworks/mash/internal/release"
	"github.com/bogworks/mash/scripts/scale/drive"
	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
	"github.com/bogworks/mash/scripts/scale/screen"
)

// wholeRun is how long a run may take before it is ended.
const wholeRun = 45 * time.Minute

// standInDir is the stand-in program's source. It is part of the test, so it is built from this checkout, not from the
// commit under test.
const standInDir = "scripts/scale/standin"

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
	fs.SetOutput(stderr)
	fs.IntVar(&p.Endpoints, "endpoints", p.Endpoints, "how many test mailboxes")
	fs.IntVar(&p.Machines, "machines", p.Machines, "how many container machines")
	fs.Usage = func() {} // printed below, once
	usage := func(w io.Writer) {
		_, _ = fmt.Fprintln(w, "usage: scripts/scale-test [--endpoints n] [--machines n] <commit>")
		fs.SetOutput(w)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		usage(stdout)
		_, _ = fmt.Fprint(stdout, "\n"+screen.Help)
		return 0
	} else if err != nil {
		usage(stderr)
		return 2
	}
	if fs.NArg() != 1 {
		usage(stderr)
		return 2
	}
	// A size that cannot be planned is found before anything is built.
	if _, err := plan.New(p); err != nil {
		_, _ = fmt.Fprintln(stderr, "error:", err)
		return 2
	}
	// broke ends a run that stops before there is anything to record.
	broke := func(err error) int {
		_, _ = fmt.Fprintln(stderr, "error:", err)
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
	ctx, cancel := context.WithTimeoutCause(ctx, wholeRun, fmt.Errorf("the run took longer than %v", wholeRun))
	defer cancel()

	_, logName, _ := drive.Names(commit)
	log, err := os.Create(filepath.Join(root, logName))
	if err != nil {
		return broke(err)
	}
	defer func() { _ = log.Close() }()
	tmp, err := os.MkdirTemp("", "scale-test-")
	if err != nil {
		return broke(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	_, _ = fmt.Fprintf(stderr, "Building the programs of %.7s.\n", commit)
	built, cause := build(ctx, root, commit, tmp, log)
	o := drive.Options{Commit: commit, Profile: p, Binaries: built.sums, Out: root, Stdout: stdout,
		Stderr: stderr, Live: terminal(stderr)}
	if cause == nil {
		o.Stage = drive.RigStage(built.rig(p), built.plugin, log)
	}
	return drive.Run(ctx, o, log, cause)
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

func (b programs) rig(p record.Profile) rig.Config {
	return rig.Config{Profile: p, Mash: b.mash, Mashctl: b.mashctl, NATSServer: b.natsServer, StandIn: b.standIn}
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
