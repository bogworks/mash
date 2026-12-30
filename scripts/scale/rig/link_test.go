package rig

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// The test binary is the fake ssh and the fake podman: a link of the name, first on PATH, starts it.
func TestMain(m *testing.M) {
	// podman gets only the rig's environment: XDG_RUNTIME_DIR carries the directory to it.
	switch filepath.Base(os.Args[0]) {
	case "ssh":
		os.Exit(fakeSSH(os.Getenv("FAKE_DIR"), os.Args[1:]))
	case "podman":
		os.Exit(fakePodman(os.Getenv("XDG_RUNTIME_DIR"), os.Args[1:]))
	}
	os.Exit(m.Run())
}

// note keeps one command line.
func note(dir, file, line string) {
	f, err := os.OpenFile(filepath.Join(dir, file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintln(f, line)
}

// fakeSecret has the shape of a seed.
var fakeSecret = "SUA" + strings.Repeat("B", 55)

// fakeSSH does what FAKE_SSH names. FAKE_INFO is what `podman info` there prints.
func fakeSSH(dir string, args []string) int {
	note(dir, "ssh.args", strings.Join(args, "\x1f"))
	note(dir, "ssh.env", os.Getenv("SSH_AUTH_SOCK"))
	mode := os.Getenv("FAKE_SSH")
	if !slices.Contains(args, "-N") {
		switch mode {
		case "refused":
			fmt.Fprintln(os.Stderr, "Permission denied (publickey) "+fakeSecret)
			return 255
		case "no podman":
			fmt.Fprintln(os.Stderr, "sh: podman: not found")
			return 127
		case "info hangs":
			note(dir, "pid", strconv.Itoa(os.Getpid()))
			time.Sleep(time.Minute)
		}
		fmt.Println("a greeting\n" + os.Getenv("FAKE_INFO"))
		return 0
	}
	note(dir, "pid", strconv.Itoa(os.Getpid()))
	fmt.Fprintln(os.Stderr, "Warning: from ssh "+fakeSecret)
	if mode == "forward fails" {
		fmt.Fprintln(os.Stderr, "Error: forwarding failed")
		return 255
	}
	note(dir, "forwards", "")
	for {
		if _, err := os.Stat(filepath.Join(dir, "die")); err == nil {
			return 255
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fakePodman answers when ssh forwards, as the socket would.
func fakePodman(dir string, args []string) int {
	note(dir, "podman.args", strings.Join(args, " "))
	if os.Getenv("SSH_AUTH_SOCK") != "" {
		note(dir, "podman.args", "the caller's environment reached podman")
	}
	_, silent := os.Stat(filepath.Join(dir, "no-answer"))
	if _, err := os.Stat(filepath.Join(dir, "forwards")); err != nil || silent == nil {
		fmt.Fprintln(os.Stderr, "cannot connect")
		return 125
	}
	return 0
}

const goodInfo = "unix:///run/user/1000/podman/podman.sock|true|amd64"

// fakes puts the fake ssh and podman first on PATH, gives them an empty TMPDIR to watch and returns their directory.
func fakes(t *testing.T, mode, info string) string {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ssh", "podman"} {
		if err := os.Symlink(self, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	tmp, err := os.MkdirTemp("", "t")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("TMPDIR", tmp)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_SSH", mode)
	t.Setenv("FAKE_INFO", info)
	t.Setenv("SSH_AUTH_SOCK", "/agent.sock")
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("XDG_RUNTIME_DIR", dir)
	return dir
}

func read(t *testing.T, dir, file string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// checkNothingLeft fails if an ssh still runs or a socket's directory is there.
func checkNothingLeft(t *testing.T, dir string) {
	t.Helper()
	for _, p := range read(t, dir, "pid") {
		pid, err := strconv.Atoi(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("ssh %d is still there: %v", pid, err)
		}
	}
	if left, err := os.ReadDir(os.Getenv("TMPDIR")); err != nil || len(left) != 0 {
		t.Errorf("left in the temporary directory: %v, %v", left, err)
	}
}

func lost(l *Link) bool {
	select {
	case <-l.Lost():
		return true
	default:
		return false
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no " + what)
		}
	}
}

func TestConnectAndClose(t *testing.T) {
	dir := fakes(t, "", goodInfo)
	var log strings.Builder
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l, err := Connect(ctx, "alice@second", &log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if l.Name != "second" || !strings.HasPrefix(l.Socket, os.Getenv("TMPDIR")+"/ms-") || len(l.Socket) > socketPathMax {
		t.Errorf("name %q, socket %q", l.Name, l.Socket)
	}
	want := []string{
		"-o BatchMode=yes -o ConnectTimeout=10 alice@second podman info --format '" + infoFormat + "'",
		"-N -T -o BatchMode=yes -o ConnectTimeout=10 -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 " +
			"-o ServerAliveCountMax=4 -o ControlMaster=no -o ControlPath=none -L " + l.Socket +
			":/run/user/1000/podman/podman.sock alice@second",
	}
	var got []string
	for _, a := range read(t, dir, "ssh.args") {
		got = append(got, strings.ReplaceAll(a, "\x1f", " "))
	}
	if !slices.Equal(got, want) {
		t.Errorf("ssh:\n%q\nwant\n%q", got, want)
	}
	if env := read(t, dir, "ssh.env"); !slices.Equal(env, []string{"/agent.sock", "/agent.sock"}) {
		t.Errorf("ssh was given %q", env)
	}
	if got := slices.Compact(read(t, dir, "podman.args")); !slices.Equal(got, []string{"--url unix://" + l.Socket + " version"}) {
		t.Errorf("podman: %q", got)
	}
	pid, err := strconv.Atoi(read(t, dir, "pid")[0])
	if err != nil {
		t.Fatal(err)
	}
	if pgid, err := syscall.Getpgid(pid); err != nil || pgid != pid {
		t.Errorf("ssh is in process group %d, %v", pgid, err)
	}
	// The end of the context that made the link does not end it.
	cancel()
	time.Sleep(100 * time.Millisecond)
	if err := syscall.Kill(pid, 0); err != nil || lost(l) {
		t.Errorf("the link ended with the context: %v, lost %v", err, lost(l))
	}
	if err := errors.Join(l.Close(), l.Close()); err != nil || lost(l) {
		t.Errorf("close: %v, lost %v", err, lost(l))
	}
	checkNothingLeft(t, dir)
	if !strings.Contains(log.String(), "ssh: Warning: from ssh[seed removed]") ||
		strings.Contains(log.String(), fakeSecret) {
		t.Errorf("log: %q", log.String())
	}
}

func TestLinkLost(t *testing.T) {
	dir := fakes(t, "", goodInfo)
	var log strings.Builder
	l, err := Connect(context.Background(), "second", &log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if lost(l) {
		t.Fatal("lost at once")
	}
	if err := os.WriteFile(filepath.Join(dir, "die"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "loss", func() bool { return lost(l) })
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	checkNothingLeft(t, dir)
}

func TestConnectErrors(t *testing.T) {
	old := socketWait
	t.Cleanup(func() { socketWait = old })
	for _, c := range []struct {
		name, mode, info, want string
		noAnswer               bool
	}{
		{name: "ssh refused", mode: "refused",
			want: "ssh to second failed: exit status 255: Permission denied (publickey)[seed removed]"},
		{name: "no podman", mode: "no podman", want: "podman info on second failed: sh: podman: not found"},
		{name: "unreadable", info: "what", want: "podman info on second gave no answer that can be read"},
		{name: "socket off", info: "/run/user/1000/podman/podman.sock|false|amd64",
			want: "podman's user socket is off on second: systemctl --user enable --now podman.socket"},
		{name: "arm64", info: "/run/user/1000/podman/podman.sock|true|arm64",
			want: "second is arm64: the programs are built for linux/amd64 only"},
		{name: "forward fails", mode: "forward fails", info: goodInfo, noAnswer: true,
			want: "ssh to second failed: Warning: from ssh[seed removed]\nError: forwarding failed"},
		{name: "no answer", info: goodInfo, noAnswer: true,
			want: "podman on second did not answer through ssh in 500ms: cannot connect"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := fakes(t, c.mode, c.info)
			// A long wait, unless the case is about its end: ssh ending must not wait for it.
			socketWait = time.Minute
			if c.name == "no answer" {
				socketWait = 500 * time.Millisecond
			}
			if c.noAnswer {
				if err := os.WriteFile(filepath.Join(dir, "no-answer"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var log strings.Builder
			start := time.Now()
			l, err := Connect(context.Background(), "ssh://bob@second:2222", &log)
			if l != nil || err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, %v; want %s", l, err, c.want)
			}
			if strings.Contains(err.Error()+log.String(), fakeSecret) {
				t.Errorf("a secret: %v %q", err, log.String())
			}
			if took := time.Since(start); took > 20*time.Second {
				t.Errorf("took %v", took)
			}
			checkNothingLeft(t, dir)
		})
	}
}

func TestConnectCancelled(t *testing.T) {
	for _, c := range []struct{ name, mode, wait string }{
		{"asking", "info hangs", "pid"},
		{"waiting for the socket", "", "podman.args"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := fakes(t, c.mode, goodInfo)
			if err := os.WriteFile(filepath.Join(dir, "no-answer"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := Connect(ctx, "second", &strings.Builder{})
				done <- err
			}()
			waitFor(t, c.wait, func() bool {
				_, err := os.Stat(filepath.Join(dir, c.wait))
				return err == nil
			})
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("error: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Connect goes on")
			}
			checkNothingLeft(t, dir)
		})
	}
}

func TestDestinations(t *testing.T) {
	for dest, want := range map[string]string{
		"second": "second", "alice@second": "second", "a@b@second": "second", "ssh://second": "second",
		"ssh://alice@second.example.org:2222": "second.example.org", "ssh://[2001:db8::1]:22": "2001:db8::1",
		"alice@2001:db8::1": "2001:db8::1",
	} {
		if got, err := hostName(dest); err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", dest, got, err, want)
		}
	}
	dir := fakes(t, "", goodInfo)
	for _, dest := range []string{"", "-oProxyCommand=x", "-second", "alice@", "ssh://"} {
		if l, err := Connect(context.Background(), dest, &strings.Builder{}); err == nil {
			_ = l.Close()
			t.Errorf("%q was taken", dest)
		}
	}
	if got := read(t, dir, "ssh.args"); got != nil {
		t.Errorf("ssh was run: %q", got)
	}
}

func TestLongTemporaryDirectory(t *testing.T) {
	dir := fakes(t, "", goodInfo)
	long := filepath.Join(os.Getenv("TMPDIR"), strings.Repeat("d", 100))
	if err := os.Mkdir(long, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", long)
	if _, err := Connect(context.Background(), "second", &strings.Builder{}); err == nil ||
		!strings.Contains(err.Error(), "too long") {
		t.Errorf("error: %v", err)
	}
	checkNothingLeft(t, dir)
}

func epoch(at time.Time) string {
	return fmt.Sprintf("%d.%06d\n", at.Unix(), at.Nanosecond()/1000)
}

// clockRuntime answers the question of the time with a clock that is off, after a wait.
type clockRuntime struct {
	*fakeRuntime
	off, wait time.Duration
}

func (c *clockRuntime) Run(ctx context.Context, cmd Cmd) (int, error) {
	if !slices.Contains(cmd.Argv, clockScript) {
		return c.fakeRuntime.Run(ctx, cmd)
	}
	time.Sleep(c.wait / 2)
	_, _ = fmt.Fprint(cmd.Stdout, epoch(time.Now().Add(c.off)))
	time.Sleep(c.wait / 2)
	return 0, nil
}

func TestLinkMeasured(t *testing.T) {
	cfg, f := twoHosts(t)
	// In no order, and with an outlier: the middle one is 0.42 ms.
	trips := "1000.000000 1000.000900\n1001.000000 1001.000100\n1002.000000 1002.000420\n" +
		"1003.000000 1003.050000\n1004.000000 1004.000200\n"
	f.answers = map[string]*string{"/dev/tcp/$1": &trips}
	var log strings.Builder
	cfg.Log = &log
	cfg.Runtime = &clockRuntime{fakeRuntime: f, off: -300 * time.Millisecond, wait: 100 * time.Millisecond}
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got := r.Links()
	trip := record.Measurement{Name: "machine 2 round trip to the server", Value: "0.42", Unit: "ms"}
	if len(got) != 3 || got[0] != trip ||
		got[1].Name != "machine 2 clock ahead" || got[1].Unit != "ms" ||
		got[2].Name != "machine 2 clock ahead, give or take" || got[2].Unit != "ms" {
		t.Fatalf("measured %+v", got)
	}
	if ms, err := strconv.Atoi(got[1].Value); err != nil || ms < -350 || ms > -250 {
		t.Errorf("clock ahead %s ms, want about -300", got[1].Value)
	}
	if ms, err := strconv.Atoi(got[2].Value); err != nil || ms < 50 || ms > 100 { // half of the 100 ms that the answer took
		t.Errorf("give or take %s ms, want about 50", got[2].Value)
	}
	if want := "clock ahead " + got[1].Value + " ms, give or take " + got[2].Value + " ms\n"; !strings.Contains(log.String(), want) {
		t.Errorf("no %q in the log: %s", want, log.String())
	}
	if !strings.Contains(log.String(), "machine 2 on second: round trip to the server 0.42 ms, clock ahead -") {
		t.Errorf("log: %s", log.String())
	}
	asked := f.linesAt(secondURL, "exec cid3 env -i PATH="+containerPath+" bash -c for i")
	if len(asked) != 1 || !strings.HasSuffix(asked[0], " roundtrip 192.0.2.10 14222") {
		t.Errorf("asked: %q", asked)
	}
}

func TestClockApart(t *testing.T) {
	for _, c := range []struct {
		name      string
		off, wait time.Duration
		want      string
	}{
		{name: "ahead", off: 3 * time.Second,
			want: "the clock of second is 3.0 s ahead of this host's: the time limits could not be judged"},
		{name: "behind", off: -3 * time.Second, want: "the clock of second is 3.0 s behind this host's: "},
		{name: "a little ahead", off: 800 * time.Millisecond},
		// 1.3 s apart, of which half of a question of 1 s may be the question's.
		{name: "within the question's time", off: 1300 * time.Millisecond, wait: time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, f := twoHosts(t)
			cfg.Runtime = &clockRuntime{fakeRuntime: f, off: c.off, wait: c.wait}
			r, err := Start(context.Background(), cfg)
			if err == nil {
				defer func() { _ = r.Close() }()
			}
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("error: %v, want %q", err, c.want)
			}
			if c.want != "" {
				if got := f.linesAt(secondURL, "rm "); len(got) != 1 {
					t.Errorf("not removed there: %q", got)
				}
			}
		})
	}
}

// With no other host nothing is measured, and no command is run for it.
func TestNothingMeasuredHere(t *testing.T) {
	cfg, f := testConfig(t)
	cfg.Publish = "192.0.2.10:14222"
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	r.stopSampling()
	for _, c := range f.calls {
		if l := strings.Join(c, " "); strings.Contains(l, "EPOCHREALTIME") {
			t.Errorf("run: %s", l)
		}
	}
	if got := r.Links(); got != nil {
		t.Errorf("measured %v", got)
	}
}

// The scripts that run in a machine's container, in a real bash against a listener here.
func TestLinkScripts(t *testing.T) {
	major, err := exec.Command("bash", "-c", "echo ${BASH_VERSINFO[0]}").Output()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := strconv.Atoi(strings.TrimSpace(string(major))); err != nil || n < 5 {
		t.Skipf("bash %q here has no EPOCHREALTIME, which came with bash 5; the machines' image has it", major)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	ip, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("bash", "-c", roundTripScript, "roundtrip", ip, port).Output()
	if err != nil || strings.Count(string(out), "\n") != 5 {
		t.Fatalf("%q, %v", out, err)
	}
	if trip, err := medianTrip(string(out)); err != nil || trip < 0 || trip > time.Second {
		t.Errorf("round trip %v, %v", trip, err)
	}
	out, err = exec.Command("bash", "-c", clockScript).Output()
	if err != nil {
		t.Fatal(err)
	}
	if at, err := epochTime(strings.TrimSpace(string(out))); err != nil || time.Since(at).Abs() > time.Minute {
		t.Errorf("clock %q: %v, %v", out, at, err)
	}
}
