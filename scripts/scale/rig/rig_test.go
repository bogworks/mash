package rig

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/scripts/scale/record"
)

// fakeRuntime answers as podman would, and keeps every command.
type fakeRuntime struct {
	mu    sync.Mutex
	calls [][]string // without the leading --url
	urls  []string   // of each call; "": this host
	envs  [][]string
	sums  []string // what sha256sum prints
	n     int
	// down is a URL at which nothing answers.
	down string
	// hook may answer a command itself: handled says that it did.
	hook func(args []string) (out string, code int, err error, handled bool)
	// answers is what a command that contains the key prints.
	answers map[string]*string
}

func (f *fakeRuntime) Run(_ context.Context, c Cmd) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	args, url := splitURL(c.Argv[1:])
	f.calls = append(f.calls, slices.Clone(args))
	f.urls = append(f.urls, url)
	f.envs = append(f.envs, c.Env)
	if c.Stdin != nil {
		if _, err := io.Copy(io.Discard, c.Stdin); err != nil {
			return -1, err
		}
	}
	out := ""
	if url != "" && url == f.down {
		if c.Stderr != nil {
			_, _ = io.WriteString(c.Stderr, "Cannot connect to Podman\nError: unable to connect to Podman socket: dial unix "+strings.TrimPrefix(url, "unix://")+": connect: no such file or directory")
		}
		return 125, nil
	}
	if f.hook != nil {
		if o, code, err, handled := f.hook(args); handled {
			if c.Stderr != nil {
				_, _ = io.WriteString(c.Stderr, o)
			}
			return code, err
		}
	}
	switch {
	case args[0] == "network" && args[1] == "create":
		out = args[len(args)-1]
	case args[0] == "run":
		f.n++
		out = fmt.Sprintf("cid%d", f.n)
	case args[0] == "inspect":
		out = "10.89.7.2\n"
	case slices.Contains(args, "sha256sum"):
		out = strings.Join(f.sums, "  x\n")
	case slices.Contains(args, roundTripScript): // 0.4 ms each
		out = strings.Repeat("1000.000000 1000.000400\n", 5)
	case slices.Contains(args, clockScript):
		out = epoch(time.Now())
	}
	for part, a := range f.answers {
		if strings.Contains(strings.Join(args, " "), part) {
			out = *a
		}
	}
	if c.Stdout != nil {
		_, _ = io.WriteString(c.Stdout, out)
	}
	return 0, nil
}

// splitURL takes a leading `--url X` off a command.
func splitURL(args []string) ([]string, string) {
	if len(args) > 1 && args[0] == "--url" {
		return args[2:], args[1]
	}
	return args, ""
}

// linesAt is the commands as lines has them, those sent to url.
func (f *fakeRuntime) linesAt(url string, prefixes ...string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for i, c := range f.calls {
		l := strings.Join(c, " ")
		if f.urls[i] != url || strings.Contains(l, "/sys/fs/cgroup") {
			continue
		}
		for _, p := range prefixes {
			if strings.HasPrefix(l, p) {
				out = append(out, l)
			}
		}
	}
	return out
}

// lines is the commands as text, those that begin with one of the prefixes.
func (f *fakeRuntime) lines(prefixes ...string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		l := strings.Join(c, " ")
		if strings.Contains(l, "/sys/fs/cgroup") {
			continue // the sampler's, which runs when it likes
		}
		for _, p := range prefixes {
			if strings.HasPrefix(l, p) {
				out = append(out, l)
			}
		}
	}
	return out
}

func (f *fakeRuntime) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls, f.urls = nil, nil
}

func removals(f *fakeRuntime) []string { return f.lines("rm ", "network rm") }

func testConfig(t *testing.T) (Config, *fakeRuntime) {
	t.Helper()
	bin, f := t.TempDir(), &fakeRuntime{}
	cfg := Config{Profile: record.Profile{Endpoints: 4, Machines: 3}, Dir: t.TempDir(), Runtime: f, SampleEvery: time.Hour}
	for name, p := range map[string]*string{"mash": &cfg.Mash, "mashctl": &cfg.Mashctl, "nats-server": &cfg.NATSServer, "standin": &cfg.StandIn} {
		*p = filepath.Join(bin, name)
		if err := os.WriteFile(*p, []byte(name), 0o755); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(name))
		f.sums = append(f.sums, hex.EncodeToString(sum[:]))
	}
	return cfg, f
}

var wantRemovals = []string{
	"rm --force --ignore --time 0 cid4",
	"rm --force --ignore --time 0 cid3",
	"rm --force --ignore --time 0 cid2",
	"rm --force --ignore --time 0 cid1",
}

func checkAllRemoved(t *testing.T, cfg Config, f *fakeRuntime) {
	t.Helper()
	s, err := ReadState(filepath.Join(cfg.Dir, IDFile))
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(wantRemovals), "network rm mash-scale-"+s.RunID+"-net")
	if got := removals(f); !slices.Equal(got, want) {
		t.Errorf("removals:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !s.Closed || len(s.Resources) != 5 || slices.ContainsFunc(s.Resources, func(r Resource) bool { return !r.Removed || r.ID == "" }) {
		t.Errorf("recorded ids: %+v", s)
	}
}

func TestStartAndClose(t *testing.T) {
	poisoned := t.TempDir()
	t.Setenv("HOME", poisoned)
	t.Setenv("XDG_CONFIG_HOME", poisoned)
	t.Setenv("MASH_SERVER", "tls://elsewhere:4222")
	cfg, f := testConfig(t)
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Endpoints(); len(got) != 4 || got[3].Machine != 3 {
		t.Errorf("endpoints: %v", got)
	}
	if len(r.sums) != 4 || len(r.Machines()) != 3 || r.ServerURL() != "tls://10.89.7.2:4222" {
		t.Errorf("binaries %v, machines %v, server %s", r.sums, r.Machines(), r.ServerURL())
	}
	if err := errors.Join(r.Close(), r.Close()); err != nil {
		t.Fatal(err)
	}
	checkAllRemoved(t, cfg, f)
	for i, c := range f.calls {
		if f.urls[i] != "" || slices.Contains(c, "--url") || slices.Contains(c, "--publish") {
			t.Errorf("with no other host: %s %q", f.urls[i], c)
		}
	}

	runs := f.lines("run ")
	if len(runs) != 4 {
		t.Fatalf("%d containers, want the server and 3 machines", len(runs))
	}
	for _, l := range runs {
		for _, want := range []string{"--rm", "--init", "--memory=8g", "--memory-swap=8g", "--cpus=2", "--label mash-scale-rig=" + r.RunID(), "--network mash-scale-"} {
			if !strings.Contains(l, want) {
				t.Errorf("%q lacks %s", l, want)
			}
		}
	}
	for i, env := range f.envs {
		for _, kv := range env {
			if k, _, _ := strings.Cut(kv, "="); k != "PATH" && k != "XDG_RUNTIME_DIR" && k != "DBUS_SESSION_BUS_ADDRESS" {
				t.Errorf("command %d was given %s", i, k)
			}
		}
	}
	for _, c := range f.calls {
		l := strings.Join(c, " ")
		if strings.Contains(l, poisoned) || strings.Contains(l, "elsewhere") {
			t.Errorf("the operator's environment is on a command line: %s", l)
		}
		if k := ScanBytes([]byte(l)); k != nil {
			t.Errorf("a secret on a command line: %v", k)
		}
		if slices.Contains(c, "mash") || slices.Contains(c, "mashctl") {
			if !strings.Contains(l, " env -i ") {
				t.Errorf("no fresh environment: %s", l)
			}
		}
	}
	// Every endpoint is made, then joined on its own machine, then every machine is checked.
	all := f.lines("exec")
	at := func(part string) []int {
		var out []int
		for i, l := range all {
			if strings.Contains(l, part) {
				out = append(out, i)
			}
		}
		return out
	}
	made, joined, checked := at("mashctl endpoint create"), at("mash join"), at("mash who")
	if len(made) != 4 || len(joined) != 3 || len(checked) != 3 || made[3] > joined[0] || joined[2] > checked[0] {
		t.Fatalf("made %v, joined %v, checked %v", made, joined, checked)
	}
	if !strings.Contains(all[joined[0]], "cid2") || !strings.HasSuffix(all[joined[0]], "alice.g1.n001.join alice.g2.n002.join") {
		t.Errorf("machine 1 joins: %s", all[joined[0]])
	}
}

func TestStartFailsAndRemovesOnlyItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name, label string
		inspectErr  bool
		removeName  bool
	}{
		{name: "nothing has the name", inspectErr: true},
		{name: "another's has the name", label: "20000101t000000z-00000000"},
		{name: "half made, with the run's label", removeName: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, f := testConfig(t)
			var runID string
			f.hook = func(args []string) (string, int, error, bool) {
				l := strings.Join(args, " ")
				if args[0] == "run" && strings.Contains(l, "-m2 ") {
					return "boom", 125, nil, true
				}
				if strings.HasPrefix(l, "container inspect") {
					if tc.inspectErr {
						return "Error: no such container", 125, nil, true
					}
					return "", 0, nil, false
				}
				return "", 0, nil, false
			}
			inner := f.hook
			f.hook = func(args []string) (string, int, error, bool) {
				if args[0] == "network" && args[1] == "create" {
					runID = strings.TrimSuffix(strings.TrimPrefix(args[len(args)-1], "mash-scale-"), "-net")
				}
				return inner(args)
			}
			rt := &labelRuntime{fakeRuntime: f, label: func() string {
				if tc.removeName {
					return runID
				}
				return tc.label
			}}
			cfg.Runtime = rt
			_, err := Start(context.Background(), cfg)
			if err == nil || !strings.Contains(err.Error(), "machine 2 did not start") || !strings.Contains(err.Error(), "boom") {
				t.Fatalf("error: %v", err)
			}
			want := []string{"rm --force --ignore --time 0 cid2", "rm --force --ignore --time 0 cid1", "network rm mash-scale-" + runID + "-net"}
			if tc.removeName {
				want = slices.Insert(want, 0, "rm --force --ignore --time 0 mash-scale-"+runID+"-m2")
			}
			if got := removals(f); !slices.Equal(got, want) {
				t.Errorf("removals %q, want %q", got, want)
			}
		})
	}
}

// labelRuntime answers `container inspect` with a label of its choosing.
type labelRuntime struct {
	*fakeRuntime
	label func() string
}

func (l *labelRuntime) Run(ctx context.Context, c Cmd) (int, error) {
	code, err := l.fakeRuntime.Run(ctx, c)
	if code == 0 && c.Argv[1] == "container" && c.Argv[2] == "inspect" {
		_, _ = io.WriteString(c.Stdout, l.label()+"\n")
	}
	return code, err
}

// A real signal, sent while the run is going, ends its context and leaves nothing.
func TestInterruptedRun(t *testing.T) {
	cfg, f := testConfig(t)
	err := Run(context.Background(), cfg, func(ctx context.Context, _ *Rig) error {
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
	checkAllRemoved(t, cfg, f)
}

func TestInterruptedStart(t *testing.T) {
	cfg, f := testConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.hook = func(args []string) (string, int, error, bool) {
		if slices.Contains(args, "init") && slices.Contains(args, "mashctl") {
			cancel()
			return "", -1, context.Canceled, true
		}
		return "", 0, nil, false
	}
	if _, err := Start(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("error: %v", err)
	}
	checkAllRemoved(t, cfg, f)
}

// What could not be removed stays in the file as not removed, and the next run does not write over it.
func TestRemovalFails(t *testing.T) {
	cfg, f := testConfig(t)
	f.hook = func(args []string) (string, int, error, bool) {
		if args[0] == "rm" && args[len(args)-1] == "cid3" {
			return "device busy", 2, nil, true
		}
		return "", 0, nil, false
	}
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err == nil || !strings.Contains(err.Error(), "cid3") {
		t.Fatalf("error: %v", err)
	}
	if got := removals(f); len(got) != 5 {
		t.Errorf("the rest was not tried: %q", got)
	}
	s, err := ReadState(filepath.Join(cfg.Dir, IDFile))
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, res := range s.Resources {
		if !res.Removed {
			left = append(left, res.ID)
		}
	}
	if s.Closed || !slices.Equal(left, []string{"cid3"}) {
		t.Errorf("closed %v, left %v", s.Closed, left)
	}
	if _, err := Start(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "did not remove") {
		t.Errorf("a second run over it: %v", err)
	}
}

func TestExecAndFaults(t *testing.T) {
	cfg, f := testConfig(t)
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	ctx := context.Background()
	f.reset()
	env := r.EndpointEnv("alice.g1.n001")
	code, err := r.Exec(ctx, 1, Command{Args: []string{StandInPath, "--x"}, Env: env, Stdin: strings.NewReader("")})
	if code != 0 || err != nil {
		t.Fatal(code, err)
	}
	want := "exec --interactive --workdir /rig/home cid2 env -i PATH=" + containerPath + " HOME=/rig/home " + strings.Join(env, " ") + " /rig/bin/standin --x"
	if got := f.lines("exec"); len(got) != 1 || got[0] != want {
		t.Errorf("exec:\n%q\nwant\n%q", got, want)
	}
	for _, bad := range []Command{{}, {Args: []string{"-i"}}, {Args: []string{"A=b"}}, {Args: []string{"x"}, Env: []string{"--x=1"}}, {Args: []string{"x"}, Env: []string{"NOVALUE"}}} {
		if _, err := r.Exec(ctx, 1, bad); err == nil {
			t.Errorf("ran %+v", bad)
		}
	}
	for _, m := range []int{0, 4} {
		if _, err := r.Exec(ctx, m, Command{Args: []string{"x"}}); err == nil || r.CutNetwork(ctx, m) == nil {
			t.Errorf("machine %d", m)
		}
	}
	f.reset()
	dir := t.TempDir()
	if err := errors.Join(r.CutNetwork(ctx, 3), r.Collect(ctx, 3, LedgerDir, dir), r.RestoreNetwork(ctx, 3), r.StopServer(ctx), r.StartServer(ctx)); err != nil {
		t.Fatal(err)
	}
	got := f.lines("network", "cp", "exec")
	for i, part := range []string{"network disconnect mash-scale-", "cp cid4:/rig/ledger/. " + dir, "network connect mash-scale-", "kill -TERM", "exec --detach cid1", "/dev/tcp/127.0.0.1/4222"} {
		if i >= len(got) || !strings.Contains(got[i], part) {
			t.Fatalf("command %d lacks %q: %q", i, part, got)
		}
	}
}

func TestSilence(t *testing.T) {
	cfg, f := testConfig(t)
	const others = `{"ifindex":1,"ifname":"lo"},{"ifindex":3,"ifname":"podman1"},{"ifindex":4,"ifname":"veth0","master":"podman1"}`
	index, links, fail := "7\n", "["+others+`,{"ifindex":7,"ifname":"veth3","master":"podman1"}]`, ""
	f.hook = func(args []string) (string, int, error, bool) {
		l := strings.Join(args, " ")
		return "it broke", 1, nil, fail != "" && strings.Contains(l, fail)
	}
	f.answers = map[string]*string{"/iflink": &index, "-json link show": &links}
	// The rig samples in the background from its start, so what the runtime reads is changed under its lock.
	change := func(p *string, to string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		*p = to
	}
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	ctx := context.Background()
	silent := func(want ...string) {
		t.Helper()
		if got := f.lines("unshare --rootless-netns ip link set", "network"); !slices.Equal(got, want) {
			t.Errorf("commands:\n%q\nwant\n%q", got, want)
		}
		f.reset()
	}
	const set = "unshare --rootless-netns ip link set dev veth3 "
	f.reset()
	if err := errors.Join(r.SilenceNetwork(ctx, 3), r.RestoreNetwork(ctx, 3)); err != nil {
		t.Fatal(err)
	}
	silent(set+"nomaster", set+"master podman1")

	// A restore that failed can be made again; after it, a cut is ended the way a cut is.
	if err := r.SilenceNetwork(ctx, 3); err != nil {
		t.Fatal(err)
	}
	change(&fail, "master podman1")
	if r.RestoreNetwork(ctx, 3) == nil {
		t.Error("a failed restore was not reported")
	}
	change(&fail, "")
	if err := r.RestoreNetwork(ctx, 3); err != nil {
		t.Fatal(err)
	}
	silent(set+"nomaster", set+"master podman1", set+"master podman1")
	if err := errors.Join(r.CutNetwork(ctx, 3), r.RestoreNetwork(ctx, 3)); err != nil {
		t.Fatal(err)
	}
	if got := f.lines("network"); len(got) != 2 || !strings.HasPrefix(got[1], "network connect ") {
		t.Errorf("a cut after a silence: %q", got)
	}
	f.reset()

	// Nothing is changed when the link is not found, and no success is reported.
	if r.SilenceNetwork(ctx, 4) == nil {
		t.Error("silenced a machine that is not there")
	}
	for _, bad := range []string{"[" + others + "]", "[" + others + `,{"ifindex":7,"ifname":"veth3"}]`, "no list"} {
		if change(&links, bad); r.SilenceNetwork(ctx, 3) == nil {
			t.Errorf("silenced with links %s", bad)
		}
	}
	silent()
}

func TestCerts(t *testing.T) {
	now := time.Now()
	c, err := newCerts("10.89.7.2", now)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(c.CA) {
		t.Fatal("no CA")
	}
	block, _ := pem.Decode(c.Cert)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: now, DNSName: "10.89.7.2"}); err != nil {
		t.Error(err)
	}
	if _, err := newCerts("server", now); err == nil {
		t.Error("a certificate for no address")
	}
}

func TestAuthority(t *testing.T) {
	a, err := newAuthority(500)
	if err != nil {
		t.Fatal(err)
	}
	op, err := jwt.DecodeOperatorClaims(strings.TrimSpace(string(a.operatorJWT)))
	if err != nil || op.SystemAccount != a.systemAccount {
		t.Fatalf("operator: %v", err)
	}
	accKP, err := nkeys.FromSeed([]byte(strings.TrimSpace(string(a.accountSeed))))
	if err != nil {
		t.Fatal(err)
	}
	if pub, _ := accKP.PublicKey(); pub != a.sharedAccount {
		t.Error("the account seed is another account's")
	}
	token, err := jwt.ParseDecoratedJWT(a.adminCreds)
	if err != nil {
		t.Fatal(err)
	}
	if user, err := jwt.DecodeUserClaims(token); err != nil || user.Issuer != a.sharedAccount {
		t.Errorf("admin user: %v", err)
	}
	conf := string(a.serverConf)
	for _, want := range []string{"tls: {", a.systemAccount + ": \"", a.sharedAccount + ": \"", "store_dir", "type: full", fmt.Sprintf("max_file_store: %d\n", accountDisk(500))} {
		if !strings.Contains(conf, want) {
			t.Errorf("server.conf lacks %q", want)
		}
	}
	if strings.Contains(conf, strings.TrimSpace(string(a.operatorSeed))) || strings.Contains(conf, strings.TrimSpace(string(a.accountSeed))) {
		t.Error("server.conf holds a seed")
	}
	if got := accountDisk(100); got != 2128<<20 {
		t.Errorf("disk for 100: %d", got)
	}
	if got := string(setupFile("tls://10.0.0.1:4222", "alice")); !strings.Contains(got, `servers: ["tls://10.0.0.1:4222"]`) || !strings.Contains(got, `owner: "alice"`) || ScanBytes([]byte(got)) != nil {
		t.Errorf("setup file:\n%s", got)
	}
}

// REQ-008: a planted seed or token is caught, also after an escaped newline in a JSON file. The secrets are made here,
// so none is in the source.
func TestLeakScan(t *testing.T) {
	a, err := newAuthority(1)
	if err != nil {
		t.Fatal(err)
	}
	c, err := newCerts("127.0.0.1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	user, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	seed, _ := user.Seed()
	token, err := jwt.ParseDecoratedJWT(a.adminCreds)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Clean: public keys, a hash, an address.
	write("record.json", fmt.Sprintf("{%q: %q, \"sha\": %q, \"to\": \"alice.g1.n001\"}\n", a.systemAccount, a.sharedAccount, strings.Repeat("ab", 32)))
	if leaks, err := ScanFiles(dir); err != nil || leaks != nil {
		t.Fatalf("clean: %v %v", leaks, err)
	}
	write("ledgers/seed.jsonl", `{"error":"bad\n`+string(seed)+`"}`)
	write("output.log", "token "+token+"\n")
	write("creds.txt", string(a.systemCreds))
	write("key.log", string(c.Key))
	leaks, err := ScanFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, l := range leaks {
		rel, _ := filepath.Rel(dir, l.File)
		found[rel+": "+l.Kind] = true
	}
	for _, want := range []string{"ledgers/seed.jsonl: seed", "output.log: token", "creds.txt: seed", "creds.txt: token", "creds.txt: credentials file", "key.log: private key"} {
		if !found[want] {
			t.Errorf("not caught: %s (found %v)", want, found)
		}
	}
	if found["record.json: seed"] {
		t.Error("a public key taken for a seed")
	}
	if got := Redact("x " + string(seed) + " " + token); ScanBytes([]byte(got)) != nil {
		t.Errorf("not redacted: %s", got)
	}
	if _, err := ScanFiles(filepath.Join(dir, "absent")); err == nil {
		t.Error("a file that is not there is not clean")
	}
}

// The runtime client runs in /, so a relative directory must not reach it as one.
func TestRelativeDir(t *testing.T) {
	cfg, f := testConfig(t)
	base := t.TempDir()
	t.Chdir(base)
	cfg.Dir = "out"
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	want := "cp cid1:/rig/server/nats.log " + filepath.Join(base, "out", ServerLogFile)
	if got := f.lines("cp cid1:"); len(got) != 1 || !strings.HasSuffix(got[0], filepath.Join(base, "out", ServerLogFile)) {
		t.Errorf("the log's copy: %q, want %q", got, want)
	}
}

// Of several starts at once on one directory, one gets it; after its Close the directory can be used again.
func TestOneStartClaimsTheDirectory(t *testing.T) {
	cfg, _ := testConfig(t)
	const n = 16
	rigs, errs := make([]*Rig, n), make([]error, n)
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-begin
			rigs[i], errs[i] = Start(context.Background(), cfg)
		})
	}
	close(begin)
	wg.Wait()
	won := 0
	for i := range n {
		if errs[i] == nil {
			won++
			if err := rigs[i].Close(); err != nil {
				t.Error(err)
			}
		} else if !strings.Contains(errs[i].Error(), "did not remove") {
			t.Errorf("start %d: %v", i, errs[i])
		}
	}
	if won != 1 {
		t.Fatalf("%d starts got the directory", won)
	}
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatalf("after Close: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Error(err)
	}
}

// A rig that is closed does not write again over the record of a newer run in the same directory.
func TestSecondCloseLeavesNewerRecord(t *testing.T) {
	cfg, _ := testConfig(t)
	a, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := ReadState(filepath.Join(cfg.Dir, IDFile))
	if err != nil {
		t.Fatal(err)
	}
	if s.RunID != b.RunID() || s.Closed || len(s.Resources) != 5 {
		t.Errorf("the newer run's record: %+v", s)
	}
}

// The whole of a private key goes, not only the line that names it.
func TestRedactPrivateKey(t *testing.T) {
	c, err := newCerts("127.0.0.1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(c.Key)
	if block == nil {
		t.Fatal("no key")
	}
	lines := strings.Split(strings.TrimSpace(string(c.Key)), "\n")
	body := lines[1 : len(lines)-1]
	for name, tc := range map[string]struct{ in, after string }{
		"whole":  {string(c.Key) + "after", "after"},
		"no end": {strings.Join(lines[:len(lines)-1], "\n") + "\nafter", ""},
	} {
		got := Redact("before " + tc.in)
		for _, l := range body {
			if strings.Contains(got, l) {
				t.Errorf("%s: the key's contents stay: %q", name, got)
				break
			}
		}
		if !strings.HasPrefix(got, "before [private key removed]") || !strings.HasSuffix(got, tc.after) || strings.Contains(got, "-----END") {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestUsage(t *testing.T) {
	var p sampler
	p.add("machine 1", parseSample("peak 3145728\ncurrent 1048576\nup 1000.10\nusage_usec 1000000\noom_kill 0\n"))
	p.add("machine 1", parseSample("current 1048576\nup 1000.15\nusage_usec 1500000\noom_kill 0\n")) // too soon: 10 CPUs
	p.add("machine 1", parseSample("current 2097152\nup 1002.10\nusage_usec 4000000\noom_kill 1\n"))
	got := Measurements([]Usage{*p.used["machine 1"]})
	want := []record.Measurement{
		{Name: "machine 1 peak memory", Value: "3", Unit: "MiB"},
		{Name: "machine 1 peak processor use", Value: "1.50", Unit: "CPUs"},
		{Name: "machine 1 killed for memory", Value: "1"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("%+v", got)
	}
}

// The real runner: the exit code, only the environment given, and a program that ends while its input is open.
func TestExecRunner(t *testing.T) {
	t.Setenv("MASH_SERVER", "tls://elsewhere:4222")
	var out strings.Builder
	code, err := execRunner{}.Run(context.Background(), Cmd{Argv: []string{"/bin/sh", "-c", `echo "[$MASH_SERVER$HOME]"; exit 3`}, Stdout: &out})
	if code != 3 || err != nil || out.String() != "[]\n" {
		t.Errorf("%d %v %q", code, err, out.String())
	}
	in, w := io.Pipe()
	defer func() { _ = w.Close() }()
	if code, err := (execRunner{}).Run(context.Background(), Cmd{Argv: []string{"/bin/sh", "-c", "exit 0"}, Stdin: in}); code != 0 || err != nil {
		t.Errorf("input left open: %d %v", code, err)
	}
}

const (
	secondSocket = "/tmp/second.sock"
	secondURL    = "unix://" + secondSocket
)

// twoHosts is testConfig with machine 2 of 3 on a second host.
func twoHosts(t *testing.T) (Config, *fakeRuntime) {
	t.Helper()
	cfg, f := testConfig(t)
	cfg.Publish = "192.0.2.10:14222"
	cfg.Remote = []RemoteHost{{Name: "second", Socket: secondSocket, Machines: []int{2}}}
	return cfg, f
}

func TestTwoHosts(t *testing.T) {
	cfg, f := twoHosts(t)
	var conf, cert string
	cfg.Runtime = &stdinRuntime{fakeRuntime: f, seen: func(in string) {
		if strings.Contains(in, "servers: [") {
			conf = in
		}
		if c := tarred(in, "rig/server/cert.pem"); c != "" {
			cert = c
		}
	}}
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	r.stopSampling() // it runs from the start, and the calls are read here without the lock
	net := "mash-scale-" + r.RunID() + "-net"
	if r.ServerURL() != "tls://192.0.2.10:14222" || !strings.Contains(conf, `servers: ["tls://192.0.2.10:14222"]`) {
		t.Errorf("server %s, setup file %q", r.ServerURL(), conf)
	}
	checkCertFor(t, cert, "192.0.2.10")
	if got := f.lines("inspect"); got != nil {
		t.Errorf("asked for an address: %q", got)
	}

	// cid1 is the server, cid2 to cid4 are machines 1 to 3.
	create := "network create --label mash-scale-rig=" + r.RunID() + " " + net
	for url, want := range map[string]int{"": 1, secondURL: 1} {
		if got := f.linesAt(url, "network create"); len(got) != want || got[0] != create {
			t.Errorf("networks at %q: %q", url, got)
		}
	}
	here, there := f.linesAt("", "run "), f.linesAt(secondURL, "run ")
	if len(here) != 3 || len(there) != 1 || !strings.Contains(there[0], "-m2 ") {
		t.Fatalf("containers here %q, there %q", here, there)
	}
	for i, l := range append(here, there...) {
		full := strings.Contains(l, "--publish 192.0.2.10:14222:4222/tcp ")
		if full != (i == 0) || strings.Contains(l, "--publish") != (i == 0) {
			t.Errorf("publish: %s", l)
		}
	}
	// Everything done in machine 2's container, and nothing else, goes to the second host.
	for i, c := range f.calls {
		l := strings.Join(c, " ")
		if c[0] == "network" || c[0] == "run" {
			continue
		}
		onSecond := slices.Contains(c, "cid3") || strings.Contains(l, " cid3:")
		if onSecond != (f.urls[i] == secondURL) {
			t.Errorf("sent to %q: %s", f.urls[i], l)
		}
	}
	for _, part := range []string{"exec cid3 env -i", "cp ", "exec -i cid3 tar -C /rig/join -xf -"} {
		if got := f.linesAt(secondURL, part); len(got) == 0 {
			t.Errorf("nothing there begins %q", part)
		}
	}

	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	if got, want := r.Machines(), []record.Machine{{Number: 1, Host: host}, {Number: 2, Host: "second"}, {Number: 3, Host: host}}; !slices.Equal(got, want) {
		t.Errorf("machines: %v, want %v", got, want)
	}
	s, err := ReadState(filepath.Join(cfg.Dir, IDFile))
	if err != nil {
		t.Fatal(err)
	}
	var recorded []string
	for _, res := range s.Resources {
		recorded = append(recorded, res.ID+"@"+res.Host)
	}
	if want := []string{net + "@", net + "@second", "cid1@", "cid2@", "cid3@second", "cid4@"}; !slices.Equal(recorded, want) {
		t.Errorf("recorded %q, want %q", recorded, want)
	}

	// The faults and the programs of the machine there.
	ctx, dir := context.Background(), t.TempDir()
	f.reset()
	code, err := r.Exec(ctx, 2, Command{Args: []string{"x"}})
	if code != 0 || err != nil {
		t.Fatal(code, err)
	}
	if err := errors.Join(r.CopyIn(ctx, 2, dir, "/rig/in"), r.Collect(ctx, 2, LedgerDir, dir), r.CutNetwork(ctx, 2), r.RestoreNetwork(ctx, 2)); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"exec --workdir /rig/home cid3 env -i PATH=" + containerPath + " HOME=/rig/home x",
		"cp " + dir + " cid3:/rig/in",
		"cp cid3:/rig/ledger/. " + dir,
		"network disconnect " + net + " cid3",
		"network connect " + net + " cid3",
	}
	if got := f.linesAt(secondURL, "exec", "cp", "network"); !slices.Equal(got, want) || !slices.Equal(f.lines("exec", "cp", "network"), want) {
		t.Errorf("commands there:\n%q\nwant\n%q", got, want)
	}
	f.reset()
	r.Sample(ctx)
	sampled := map[string]string{}
	for i, c := range f.calls {
		sampled[c[1]] = f.urls[i]
	}
	if want := map[string]string{"cid1": "", "cid2": "", "cid3": secondURL, "cid4": ""}; !maps.Equal(sampled, want) {
		t.Errorf("sampled %v, want %v", sampled, want)
	}

	f.reset()
	if err := r.SilenceNetwork(ctx, 2); err == nil || err.Error() != "rig: machine 2 is on second: only a machine on this host can be silenced" {
		t.Errorf("silence there: %v", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("commands for a refused silence: %q", f.calls)
	}

	// An error names the host, after the verb.
	f.mu.Lock()
	f.down = secondURL
	f.mu.Unlock()
	if err := r.CutNetwork(ctx, 2); err == nil || !strings.Contains(err.Error(), "podman network on second: exit 125: ") {
		t.Errorf("error: %v", err)
	}
	f.mu.Lock()
	f.down = ""
	f.mu.Unlock()

	f.reset()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	for url, want := range map[string][]string{
		"":        {"rm --force --ignore --time 0 cid4", "rm --force --ignore --time 0 cid2", "rm --force --ignore --time 0 cid1", "network rm " + net},
		secondURL: {"rm --force --ignore --time 0 cid3", "network rm " + net},
	} {
		if got := f.linesAt(url, "rm ", "network rm"); !slices.Equal(got, want) {
			t.Errorf("removals at %q: %q, want %q", url, got, want)
		}
	}
}

// stdinRuntime shows what a command was given to read.
type stdinRuntime struct {
	*fakeRuntime
	seen func(string)
}

func (s *stdinRuntime) Run(ctx context.Context, c Cmd) (int, error) {
	if c.Stdin != nil {
		b, err := io.ReadAll(c.Stdin)
		if err != nil {
			return -1, err
		}
		s.seen(string(b))
		c.Stdin = strings.NewReader(string(b))
	}
	return s.fakeRuntime.Run(ctx, c)
}

// A host that does not answer keeps its things recorded; those of the others are removed. Its socket being gone reads
// as "no such file", which must not pass for the thing being gone.
func TestOtherHostDownAtRemoval(t *testing.T) {
	cfg, f := twoHosts(t)
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.stopSampling()
	f.reset()
	f.mu.Lock()
	f.down = secondURL
	f.mu.Unlock()
	if err := r.Close(); err == nil || !strings.Contains(err.Error(), "cid3") || !strings.Contains(err.Error(), "podman rm on second") || !strings.Contains(err.Error(), "podman network on second") {
		t.Fatalf("error: %v", err)
	}
	if got := f.linesAt("", "rm ", "network rm"); len(got) != 4 {
		t.Errorf("removals here: %q", got)
	}
	s, err := ReadState(filepath.Join(cfg.Dir, IDFile))
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, res := range s.Resources {
		if !res.Removed {
			left = append(left, string(res.Kind)+"@"+res.Host)
		}
	}
	if s.Closed || !slices.Equal(left, []string{"network@second", "container@second"}) {
		t.Errorf("closed %v, left %v", s.Closed, left)
	}

	f.mu.Lock()
	f.down = ""
	f.mu.Unlock()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

// A container whose making was not heard of is looked for by name on its own host, and stays recorded when that host
// does not answer.
func TestOtherHostDownAtStart(t *testing.T) {
	cfg, f := twoHosts(t)
	f.hook = func(args []string) (string, int, error, bool) {
		if args[0] == "run" && strings.Contains(strings.Join(args, " "), "-m2 ") {
			f.down = secondURL // under the lock of Run
			return "boom", 125, nil, true
		}
		return "", 0, nil, false
	}
	if _, err := Start(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "podman run on second: exit 125: boom") {
		t.Fatalf("error: %v", err)
	}
	if got := f.linesAt(secondURL, "container inspect", "network rm"); len(got) != 2 {
		t.Errorf("tried there: %q", got)
	}
	s, err := ReadState(filepath.Join(cfg.Dir, IDFile))
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, res := range s.Resources {
		if !res.Removed {
			left = append(left, string(res.Kind)+"@"+res.Host)
		}
	}
	if s.Closed || !slices.Equal(left, []string{"network@second", "container@second"}) {
		t.Errorf("closed %v, left %v", s.Closed, left)
	}
}

// With Publish alone, and an IPv6 address: all use it, and the certificate is for it.
func TestPublishIPv6(t *testing.T) {
	cfg, f := testConfig(t)
	cfg.Publish = "[2001:db8::1]:14222"
	var cert string
	cfg.Runtime = &stdinRuntime{fakeRuntime: f, seen: func(in string) {
		if c := tarred(in, "rig/server/cert.pem"); c != "" {
			cert = c
		}
	}}
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if r.ServerURL() != "tls://[2001:db8::1]:14222" {
		t.Errorf("server %s", r.ServerURL())
	}
	if got := f.lines("run "); !strings.Contains(got[0], "--publish [2001:db8::1]:14222:4222/tcp ") {
		t.Errorf("server: %s", got[0])
	}
	checkCertFor(t, cert, "2001:db8::1")
}

// tarred is the file of that name in a tar stream; "" when the input is none or has no such file.
func tarred(in, name string) string {
	for r := tar.NewReader(strings.NewReader(in)); ; {
		h, err := r.Next()
		if err != nil {
			return ""
		}
		if h.Name == name {
			b, _ := io.ReadAll(r)
			return string(b)
		}
	}
}

func checkCertFor(t *testing.T, cert, ip string) {
	t.Helper()
	block, _ := pem.Decode([]byte(cert))
	if block == nil {
		t.Fatal("no certificate was put in the server")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := leaf.VerifyHostname(ip); err != nil {
		t.Error(err)
	}
}

func TestRefusedHosts(t *testing.T) {
	second := func(change func(*RemoteHost)) func(*Config) {
		return func(c *Config) { change(&c.Remote[0]) }
	}
	another := func(h RemoteHost) func(*Config) {
		return func(c *Config) { c.Remote = append(c.Remote, h) }
	}
	publish := func(p string) func(*Config) { return func(c *Config) { c.Publish = p } }
	for name, tc := range map[string]struct {
		change func(*Config)
		want   string
	}{
		"no publish":           {publish(""), "needs Publish"},
		"no port":              {publish("192.0.2.10"), "not IP:PORT"},
		"a name":               {publish("alice:4222"), "IP address"},
		"unspecified":          {publish("0.0.0.0:4222"), "IP address"},
		"unspecified IPv6":     {publish("[::]:4222"), "IP address"},
		"loopback":             {publish("127.0.0.1:4222"), "IP address"},
		"loopback IPv6":        {publish("[::1]:4222"), "IP address"},
		"port 0":               {publish("192.0.2.10:0"), "port"},
		"port too high":        {publish("192.0.2.10:65536"), "port"},
		"port a word":          {publish("192.0.2.10:nats"), "port"},
		"no name":              {second(func(h *RemoteHost) { h.Name = "" }), "no name"},
		"no socket":            {second(func(h *RemoteHost) { h.Socket = "" }), "socket path"},
		"relative socket":      {second(func(h *RemoteHost) { h.Socket = "second.sock" }), "socket path"},
		"long socket":          {second(func(h *RemoteHost) { h.Socket = "/" + strings.Repeat("s", 107) }), "socket path"},
		"no machine":           {second(func(h *RemoteHost) { h.Machines = nil }), "no machine"},
		"machine 0":            {second(func(h *RemoteHost) { h.Machines = []int{0} }), "machine 0"},
		"machine too high":     {second(func(h *RemoteHost) { h.Machines = []int{4} }), "machine 4"},
		"machine twice":        {second(func(h *RemoteHost) { h.Machines = []int{2, 2} }), "listed twice"},
		"machine on two hosts": {another(RemoteHost{Name: "bob", Socket: "/tmp/bob.sock", Machines: []int{2}}), "listed twice"},
		"name twice":           {another(RemoteHost{Name: "second", Socket: "/tmp/bob.sock", Machines: []int{3}}), "there twice"},
		"socket twice":         {another(RemoteHost{Name: "bob", Socket: secondSocket, Machines: []int{3}}), "socket of another"},
	} {
		cfg, f := twoHosts(t)
		tc.change(&cfg)
		r, err := Start(context.Background(), cfg)
		if err == nil {
			_ = r.Close()
		}
		if err == nil || !strings.HasPrefix(err.Error(), "rig: ") || !strings.Contains(err.Error(), tc.want) || len(f.calls) != 0 {
			t.Errorf("%s: %v, %d commands", name, err, len(f.calls))
		}
	}
	cfg, _ := twoHosts(t)
	cfg.Remote[0].Socket = "/" + strings.Repeat("s", 106)
	if _, err := cfg.withDefaults(); err != nil {
		t.Errorf("a socket path of 107 bytes: %v", err)
	}
}
