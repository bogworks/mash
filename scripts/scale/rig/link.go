package rig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// Link is a connection to the podman of another host: a socket on this one that ssh forwards to that host's.
type Link struct {
	Socket string // the path, on this host, at which that host's podman answers
	Name   string // the host part of the destination: its label in the record and in messages

	dir   string
	pid   int           // of ssh, which leads its own process group
	lost  chan struct{} // closed when ssh ended before Close
	ended chan struct{} // closed when ssh is waited for and what it said is logged
	said  string        // the last of its stderr; read only after ended

	mu      sync.Mutex // closing
	closing bool
	once    sync.Once
	err     error // of Close
}

const (
	infoWait  = time.Minute // for the first command: ssh's own limit is only for the connection
	retryWait = 200 * time.Millisecond
	endWait   = 5 * time.Second // for ssh to end when asked
)

// socketWait is how long the forwarded socket may take to answer. A test makes it short.
var socketWait = 20 * time.Second

// infoFormat asks for what Connect must know of the other host.
const infoFormat = "{{.Host.RemoteSocket.Path}}|{{.Host.RemoteSocket.Exists}}|{{.Host.Arch}}"

// Connect forwards a socket on this host to the podman of dest, which is an ssh destination, and returns when that
// podman answers on it. ssh runs as the caller's own does, with its environment, and asks nothing. ctx ends the
// attempt, not the link: only Close does that. What ssh says on stderr goes to log.
func Connect(ctx context.Context, dest string, log io.Writer) (*Link, error) {
	name, err := hostName(dest)
	if err != nil {
		return nil, err
	}
	remote, err := remoteSocket(ctx, dest, name, log)
	if err != nil {
		return nil, err
	}
	// A short name: the whole path of a socket has a limit.
	dir, err := os.MkdirTemp("", "ms-")
	if err != nil {
		return nil, err
	}
	l := &Link{Socket: filepath.Join(dir, "s"), Name: name, dir: dir,
		lost: make(chan struct{}), ended: make(chan struct{})}
	if len(l.Socket) > socketPathMax {
		return nil, errors.Join(fmt.Errorf("rig: the temporary directory's path is too long for a socket (over %d bytes)",
			socketPathMax), os.RemoveAll(dir))
	}
	if err := l.forward(dest, remote, log); err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	if err := l.answers(ctx); err != nil {
		return nil, errors.Join(err, l.Close())
	}
	return l, nil
}

// hostName is the host of an ssh destination, without the user and, of an ssh:// one, the port.
func hostName(dest string) (string, error) {
	// ssh would take a leading "-" for an option.
	if dest == "" || strings.HasPrefix(dest, "-") {
		return "", errors.New("rig: the other host's ssh destination is empty or begins with \"-\"")
	}
	name := dest[strings.LastIndex(dest, "@")+1:]
	if strings.HasPrefix(dest, "ssh://") {
		u, err := url.Parse(dest)
		if err != nil {
			return "", errors.New("rig: the other host's ssh destination is not one")
		}
		name = u.Hostname()
	}
	if name == "" {
		return "", errors.New("rig: the other host's ssh destination names no host")
	}
	return name, nil
}

// remoteSocket asks the other host where its podman API socket is, and refuses a host that cannot be used.
func remoteSocket(ctx context.Context, dest, name string, log io.Writer) (string, error) {
	ictx, cancel := context.WithTimeout(ctx, infoWait)
	defer cancel()
	// The quotes are for the other host's shell.
	cmd := exec.CommandContext(ictx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", dest,
		"podman", "info", "--format", "'"+infoFormat+"'")
	var out strings.Builder
	var errOut tail
	cmd.Stdout, cmd.Stderr = &out, &errOut
	ownGroup(cmd)
	err := cmd.Run()
	logSSH(log, errOut.text())
	var ee *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("rig: connecting to %s: %w", name, ctx.Err())
	case ictx.Err() != nil:
		return "", fmt.Errorf("rig: %s did not answer in %v", name, infoWait)
	case errors.As(err, &ee) && ee.ExitCode() != 255: // 255 is ssh's own
		return "", fmt.Errorf("rig: podman info on %s failed: %s", name, errOut.text())
	case err != nil && !errors.Is(err, exec.ErrWaitDelay):
		return "", fmt.Errorf("rig: ssh to %s failed: %w: %s", name, err, errOut.text())
	}
	// The last line: a login may print others before it.
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	f := strings.Split(strings.TrimSpace(lines[len(lines)-1]), "|")
	if len(f) != 3 {
		return "", fmt.Errorf("rig: podman info on %s gave no answer that can be read", name)
	}
	socket := strings.TrimPrefix(f[0], "unix://") // podman 4.9 may give it either way
	switch {
	case f[1] != "true" || !filepath.IsAbs(socket):
		return "", fmt.Errorf("rig: podman's user socket is off on %s: systemctl --user enable --now podman.socket", name)
	case f[2] != "amd64":
		return "", fmt.Errorf("rig: %s is %s: the programs are built for linux/amd64 only", name, f[2])
	}
	return socket, nil
}

// ownGroup gives a command a process group of its own, as execRunner does, and ends all of it with the context.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = endWait
}

func logSSH(log io.Writer, said string) {
	if said != "" {
		_, _ = fmt.Fprintf(log, "ssh: %s\n", said)
	}
}

// forward starts the one ssh that carries everything: a server refuses many connections made at once. It is in a
// process group of its own, so that a Ctrl-C does not end it before the containers are removed through it.
func (l *Link) forward(dest, remote string, log io.Writer) error {
	// A pipe of our own, so that Wait returns when ssh ends, whatever it left holding its stderr.
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.Command("ssh", "-N", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
		"-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4",
		"-o", "ControlMaster=no", "-o", "ControlPath=none", "-L", l.Socket+":"+remote, dest)
	cmd.Stderr = write
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	_ = write.Close()
	if err != nil {
		_ = read.Close()
		return fmt.Errorf("rig: ssh to %s did not start: %w", l.Name, err)
	}
	l.pid = cmd.Process.Pid
	go l.wait(cmd, read, log)
	return nil
}

func (l *Link) wait(cmd *exec.Cmd, stderr *os.File, log io.Writer) {
	defer close(l.ended)
	var errOut tail
	read := make(chan struct{})
	go func() {
		defer close(read)
		_, _ = io.Copy(&errOut, stderr)
	}()
	_ = cmd.Wait()
	select {
	case <-read:
	case <-time.After(time.Second):
	}
	_ = stderr.Close() // which ends the copy, if it goes on
	<-read
	l.said = errOut.text()
	logSSH(log, l.said)
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closing {
		close(l.lost)
	}
}

// answers returns when the other podman answers on the socket, or with why it does not.
func (l *Link) answers(ctx context.Context) error {
	actx, cancel := context.WithTimeout(ctx, socketWait)
	defer cancel()
	go func() {
		select {
		case <-l.ended:
			cancel()
		case <-actx.Done():
		}
	}()
	var errOut tail
	for actx.Err() == nil {
		cmd := exec.CommandContext(actx, "podman", "--url", "unix://"+l.Socket, "version")
		cmd.Env, cmd.Dir, cmd.Stderr = runtimeEnv(nil), "/", &errOut
		ownGroup(cmd)
		if err := cmd.Run(); err == nil {
			return nil
		}
		select {
		case <-actx.Done():
		case <-time.After(retryWait):
		}
	}
	select {
	case <-l.ended:
		return fmt.Errorf("rig: ssh to %s failed: %s", l.Name, l.said)
	default:
	}
	if ctx.Err() != nil {
		return fmt.Errorf("rig: connecting to %s: %w", l.Name, ctx.Err())
	}
	return fmt.Errorf("rig: podman on %s did not answer through ssh in %v: %s", l.Name, socketWait, errOut.text())
}

// Lost is closed when ssh ended before Close: nothing on the other host can be reached any more.
func (l *Link) Lost() <-chan struct{} { return l.lost }

// Close ends ssh, waits for it and removes the socket's directory.
func (l *Link) Close() error {
	l.once.Do(func() {
		l.mu.Lock()
		l.closing = true
		l.mu.Unlock()
		select {
		case <-l.ended:
		default:
			_ = syscall.Kill(-l.pid, syscall.SIGTERM)
			select {
			case <-l.ended:
			case <-time.After(endWait):
				_ = syscall.Kill(-l.pid, syscall.SIGKILL)
				<-l.ended
			}
		}
		l.err = os.RemoveAll(l.dir)
	})
	return l.err
}

// roundTripScript times connections to address $1 port $2, from the start of each to its end.
const roundTripScript = `for i in 1 2 3 4 5; do
a=$EPOCHREALTIME
exec 3<>"/dev/tcp/$1/$2" || exit 1
b=$EPOCHREALTIME
exec 3>&-
echo "$a $b"
done`

const clockScript = `echo "$EPOCHREALTIME"`

// clockApartMax is how far the clock of another host may be from this one's.
const clockApartMax = time.Second

// measureLinks takes, for each machine on another host, its round trip to the server and how its clock stands to this
// host's. The ledger's times come from the machines' own clocks, so clocks far apart would spoil the time limits.
func (r *Rig) measureLinks(ctx context.Context) error {
	for i, c := range r.machines {
		if c.host.Name == "" {
			continue
		}
		if err := r.measureLink(ctx, i+1, c); err != nil {
			return err
		}
	}
	return nil
}

func (r *Rig) measureLink(ctx context.Context, m int, c container) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ip, port, err := net.SplitHostPort(r.cfg.Publish)
	if err != nil {
		return err
	}
	out, err := r.execIn(ctx, c, nil, "bash", "-c", roundTripScript, "roundtrip", ip, port)
	if err != nil {
		return fmt.Errorf("machine %d: the round trip to the server: %w", m, err)
	}
	trip, err := medianTrip(out)
	if err != nil {
		return fmt.Errorf("machine %d: the round trip to the server: %w", m, err)
	}
	before := time.Now()
	out, err = r.execIn(ctx, c, nil, "bash", "-c", clockScript)
	round := time.Since(before)
	if err != nil {
		return fmt.Errorf("machine %d: its clock: %w", m, err)
	}
	theirs, err := epochTime(strings.TrimSpace(out))
	if err != nil {
		return fmt.Errorf("machine %d: its clock: %w", m, err)
	}
	// The answer was given at some time during the question: compare with the middle of it.
	ahead := theirs.Sub(before.Add(round / 2))
	ms := strconv.FormatFloat(trip.Seconds()*1000, 'f', 2, 64)
	aheadMS := strconv.FormatInt(ahead.Round(time.Millisecond).Milliseconds(), 10)
	marginMS := strconv.FormatInt((round / 2).Round(time.Millisecond).Milliseconds(), 10)
	r.logf("machine %d on %s: round trip to the server %s ms, clock ahead %s ms, give or take %s ms",
		m, c.host.Name, ms, aheadMS, marginMS)
	r.links = append(r.links,
		record.Measurement{Name: fmt.Sprintf("machine %d round trip to the server", m), Value: ms, Unit: "ms"},
		record.Measurement{Name: fmt.Sprintf("machine %d clock ahead", m), Value: aheadMS, Unit: "ms"},
		record.Measurement{Name: fmt.Sprintf("machine %d clock ahead, give or take", m), Value: marginMS, Unit: "ms"})
	if ahead.Abs()-round/2 > clockApartMax {
		how := "ahead of"
		if ahead < 0 {
			how = "behind"
		}
		return fmt.Errorf("the clock of %s is %.1f s %s this host's: the time limits could not be judged",
			c.host.Name, ahead.Abs().Seconds(), how)
	}
	return nil
}

// epochTime reads bash's EPOCHREALTIME.
func epochTime(s string) (time.Time, error) {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not a time", s)
	}
	return time.UnixMicro(int64(v * 1e6)), nil
}

// medianTrip is the middle one of the times that roundTripScript printed.
func medianTrip(out string) (time.Duration, error) {
	var trips []time.Duration
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		a, b, _ := strings.Cut(line, " ")
		from, err1 := epochTime(a)
		to, err2 := epochTime(b)
		if err := errors.Join(err1, err2); err != nil {
			return 0, err
		}
		trips = append(trips, to.Sub(from))
	}
	slices.Sort(trips)
	return trips[len(trips)/2], nil
}

// Links is what was measured of the machines on other hosts, for the record. It is empty when there are none.
func (r *Rig) Links() []record.Measurement { return slices.Clone(r.links) }
