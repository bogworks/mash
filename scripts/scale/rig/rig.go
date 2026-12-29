package rig

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// DefaultImage is the image of every container: the pinned Debian that scripts/liveat builds on. Nothing is built from
// it; the binaries are copied into the running containers.
const DefaultImage = "docker.io/library/debian:bookworm-slim@sha256:734a72b3d6142a71993b4bc580ca01d8ca687f77a2c422d96a961d3376b179bc"

// IDFile is the name of the recorded-id file in Config.Dir.
const IDFile = "rig-ids.json"

// lockFile is the file in Config.Dir that a start locks while it claims the directory.
const lockFile = "rig.lock"

// ServerLogFile is the name under which Close keeps the server's log in Config.Dir.
const ServerLogFile = "server.log"

// Config says what to make. Profile, Dir and the four programs are needed.
type Config struct {
	Profile record.Profile // Endpoints and Machines are used
	Dir     string         // on this host, for the recorded-id file and the server's log; made if needed

	// The programs, each a static Linux binary (or a script the image can run) on this host.
	Mash, Mashctl, NATSServer, StandIn string

	Image       string        // "": DefaultImage
	Memory      string        // of each container, with no swap on top; "": 8g
	CPUs        float64       // of each container; 0: 2
	SampleEvery time.Duration // of memory and processor use; 0: 5s
	Log         io.Writer     // what the rig is doing, one line a step; nil: nowhere
	Runtime     Runner        // nil: runs podman

	Remote []RemoteHost // the hosts other than this one; a machine none of them lists is on this one
	// Publish is "IP:PORT" of this host at which the server is reached. When set, every machine and the server's own
	// mashctl use it, not only those elsewhere, so that all go the same way. Needed when Remote is not empty.
	Publish string
}

// RemoteHost is a host other than this one that has machines of the run.
type RemoteHost struct {
	Name     string // its label in the record and in messages
	Socket   string // the absolute path, on this host, of a unix socket on which that host's podman answers
	Machines []int  // the numbers of the machines on it
}

// socketPathMax is the longest path of a unix socket that the kernel takes.
const socketPathMax = 107

func (c Config) withDefaults() (Config, error) {
	if c.Image == "" {
		c.Image = DefaultImage
	}
	if c.Memory == "" {
		c.Memory = "8g"
	}
	if c.CPUs == 0 {
		c.CPUs = 2
	}
	if c.SampleEvery == 0 {
		c.SampleEvery = 5 * time.Second
	}
	if c.Log == nil {
		c.Log = io.Discard
	}
	if c.Runtime == nil {
		c.Runtime = execRunner{}
	}
	if err := c.Profile.Validate(); err != nil {
		return c, err
	}
	if c.CPUs < 0 || c.SampleEvery < 0 {
		return c, errors.New("rig: a cap or an interval is negative")
	}
	if c.Dir == "" {
		return c, errors.New("rig: no directory")
	}
	c.Remote = slices.Clone(c.Remote)
	return c, c.checkHosts()
}

// CheckPublish says what is wrong with a Config.Publish, so that a caller can refuse it before it builds anything.
func CheckPublish(publish string) error {
	host, port, err := net.SplitHostPort(publish)
	if err != nil {
		return errors.New("rig: Publish is not IP:PORT")
	}
	// The others dial it and the certificate names it, so it must be an address that means this host to them.
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() || ip.IsLoopback() {
		return errors.New("rig: Publish needs an IP address that is not unspecified or loopback")
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return errors.New("rig: Publish needs a port from 1 to 65535")
	}
	return nil
}

func (c Config) checkHosts() error {
	if c.Publish != "" {
		if err := CheckPublish(c.Publish); err != nil {
			return err
		}
	} else if len(c.Remote) > 0 {
		return errors.New("rig: another host needs Publish")
	}
	names, sockets, listed := map[string]bool{}, map[string]bool{}, map[int]bool{}
	for _, h := range c.Remote {
		switch {
		case h.Name == "":
			return errors.New("rig: a host has no name")
		case names[h.Name]:
			return fmt.Errorf("rig: host %s is there twice", h.Name)
		case !filepath.IsAbs(h.Socket) || len(h.Socket) > socketPathMax:
			return fmt.Errorf("rig: host %s needs an absolute socket path of at most %d bytes", h.Name, socketPathMax)
		case sockets[h.Socket]:
			return fmt.Errorf("rig: host %s has the socket of another", h.Name)
		case len(h.Machines) == 0:
			return fmt.Errorf("rig: host %s has no machine", h.Name)
		}
		names[h.Name], sockets[h.Socket] = true, true
		for _, m := range h.Machines {
			if m < 1 || m > c.Profile.Machines || listed[m] {
				return fmt.Errorf("rig: host %s: machine %d is out of range or listed twice", h.Name, m)
			}
			listed[m] = true
		}
	}
	return nil
}

// Rig is one set of machines and their server.
type Rig struct {
	cfg       Config
	rt        Runner
	env       []string
	idFile    string
	network   string
	server    container
	machines  []container // machine 1 first
	endpoints []record.Endpoint
	sums      map[string]string
	serverURL string

	mu       sync.Mutex // state and silenced
	closing  sync.Mutex // one Close at a time
	state    State
	silenced map[int]hostLink // by machine

	links []record.Measurement // of the machines on other hosts; set while the rig starts and only read after
	usage sampler
}

// container is one container and the host it is on. It is set while the rig starts and only read after.
type container struct {
	id   string
	host RemoteHost // the zero value: this host
}

// hostOf is the host machine m is to be on.
func (r *Rig) hostOf(m int) RemoteHost {
	for _, h := range r.cfg.Remote {
		if slices.Contains(h.Machines, m) {
			return h
		}
	}
	return RemoteHost{}
}

// Run starts a rig, calls fn and removes the rig, whatever fn did. SIGINT, SIGTERM and SIGHUP end fn's context; the
// removal then still happens. The error says what went wrong, in starting, in fn and in removing.
func Run(ctx context.Context, cfg Config, fn func(context.Context, *Rig) error) (err error) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	r, err := Start(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	if err := fn(ctx, r); err != nil {
		return err
	}
	return ctx.Err()
}

func newRunID(now time.Time) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return now.UTC().Format("20060102t150405z") + "-" + hex.EncodeToString(b[:]), nil
}

// Start makes the network and the containers, the server with a certificate authority of the run's own, the owner and
// the endpoints, and puts each endpoint on its machine. When it returns a rig, every machine has reached the server and
// no mail has been sent. When it fails or ctx ends, what it made is removed. The caller must Close the rig.
func Start(ctx context.Context, cfg Config) (*Rig, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	// The runtime client runs in /: a path it is given must be absolute.
	if cfg.Dir, err = filepath.Abs(cfg.Dir); err != nil {
		return nil, err
	}
	r := &Rig{cfg: cfg, rt: cfg.Runtime, env: runtimeEnv(nil), endpoints: record.Endpoints(cfg.Profile), sums: map[string]string{}}
	programs := map[string]string{"mash": cfg.Mash, "mashctl": cfg.Mashctl, "nats-server": cfg.NATSServer, "standin": cfg.StandIn}
	for name, p := range programs {
		if programs[name], r.sums[name], err = program(p); err != nil {
			return nil, fmt.Errorf("rig: %s: %w", name, err)
		}
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, err
	}
	r.idFile = filepath.Join(cfg.Dir, IDFile)
	if err := r.claim(); err != nil {
		return nil, err
	}
	if err := r.start(ctx, programs); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("interrupted: %w", ctx.Err())
		}
		return nil, errors.Join(err, r.Close())
	}
	return r, nil
}

// claim writes a new run's state over none, or over that of a run that removed all it made. It holds a lock on the
// directory while it looks and writes, so that of two starts at once only one gets it.
func (r *Rig) claim() error {
	lock, err := os.OpenFile(filepath.Join(r.cfg.Dir, lockFile), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close() // which unlocks it
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("rig: locking %s: %w", lock.Name(), err)
	}
	switch old, err := ReadState(r.idFile); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("rig: %s: %w", r.idFile, err)
	case !old.Closed:
		return fmt.Errorf("rig: %s is from a run that did not remove all it made (run %s): look there first", r.idFile, old.RunID)
	}
	id, err := newRunID(time.Now())
	if err != nil {
		return err
	}
	r.state = State{RunID: id, PID: os.Getpid()}
	return r.save()
}

// program gives the real path and the sha256 of a program on the host.
func program(p string) (string, string, error) {
	if p == "" {
		return "", "", errors.New("no path")
	}
	p, err := filepath.Abs(p)
	if err != nil {
		return "", "", err
	}
	if p, err = filepath.EvalSymlinks(p); err != nil {
		return "", "", err
	}
	f, err := os.Open(p)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", "", err
	}
	return p, hex.EncodeToString(h.Sum(nil)), nil
}

func (r *Rig) logf(format string, args ...any) {
	fmt.Fprintf(r.cfg.Log, format+"\n", args...)
}

// runArgs is the command line that starts one container, with more options if given. It only sleeps; everything in it
// is started by exec, so that stopping the server does not stop, and so remove, its container.
func (r *Rig) runArgs(name string, more ...string) []string {
	a := []string{"run", "--detach", "--rm", "--init", "--name", name, "--hostname", name[strings.LastIndex(name, "-")+1:],
		"--network", r.network, "--label", labelKey + "=" + r.state.RunID,
		"--memory=" + r.cfg.Memory, "--memory-swap=" + r.cfg.Memory, fmt.Sprintf("--cpus=%g", r.cfg.CPUs),
		"--pids-limit=16384"} // the default, 2048, is about what 33 endpoints' threads come to
	return append(append(a, more...), r.cfg.Image, "sleep", "infinity")
}

func (r *Rig) start(ctx context.Context, programs map[string]string) error {
	base := "mash-scale-" + r.state.RunID
	r.network = base + "-net"
	r.logf("run %s: network %s", r.state.RunID, r.network)
	for _, h := range append([]RemoteHost{{}}, r.cfg.Remote...) {
		if _, err := r.create(ctx, h, NetworkResource, r.network, "network", "create", "--label", labelKey+"="+r.state.RunID, r.network); err != nil {
			return fmt.Errorf("the network was not made: %w", err)
		}
	}

	r.logf("starting the server and %d machines", r.cfg.Profile.Machines)
	name := base + "-server"
	var publish []string
	if r.cfg.Publish != "" {
		publish = []string{"--publish", fmt.Sprintf("%s:%d/tcp", r.cfg.Publish, serverPort)}
	}
	id, err := r.create(ctx, RemoteHost{}, ContainerResource, name, r.runArgs(name, publish...)...)
	if err != nil {
		return fmt.Errorf("the server's container did not start: %w", err)
	}
	r.server = container{id: id}
	if err := r.copyPrograms(ctx, r.server, programs, "mashctl", "nats-server"); err != nil {
		return fmt.Errorf("the server's container: %w", err)
	}
	for m := 1; m <= r.cfg.Profile.Machines; m++ {
		name := fmt.Sprintf("%s-m%d", base, m)
		on := r.hostOf(m)
		id, err := r.create(ctx, on, ContainerResource, name, r.runArgs(name)...)
		if err != nil {
			return fmt.Errorf("machine %d did not start: %w", m, err)
		}
		c := container{id: id, host: on}
		r.machines = append(r.machines, c)
		if err := r.copyPrograms(ctx, c, programs, "mash", "mashctl", "standin"); err != nil {
			return fmt.Errorf("machine %d: %w", m, err)
		}
	}
	if err := r.setupServer(ctx); err != nil {
		return fmt.Errorf("the server: %w", err)
	}
	if err := r.setupEndpoints(ctx); err != nil {
		return err
	}
	if err := r.CheckReach(ctx); err != nil {
		return err
	}
	if err := r.measureLinks(ctx); err != nil {
		return err
	}
	r.startSampling()
	return nil
}

// execIn runs a command in a container with a fresh environment: `env -i` drops what the image and the runtime set.
func (r *Rig) execIn(ctx context.Context, c container, env []string, args ...string) (string, error) {
	a := append([]string{"exec", c.id, "env", "-i", "PATH=" + containerPath}, env...)
	return r.podmanOn(ctx, c.host, nil, append(a, args...)...)
}

const containerPath = BinDir + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// copyPrograms copies the named programs into a container and checks that what arrived is what was hashed.
func (r *Rig) copyPrograms(ctx context.Context, c container, programs map[string]string, names ...string) error {
	if _, err := r.execIn(ctx, c, nil, "mkdir", "-p", BinDir, HomeDir, LedgerDir, joinDir, adminIn, joinOut, serverDir); err != nil {
		return err
	}
	check := []string{"sha256sum"}
	for _, n := range names {
		if _, err := r.podmanOn(ctx, c.host, nil, "cp", programs[n], c.id+":"+BinDir+"/"+n); err != nil {
			return fmt.Errorf("copying %s: %w", n, err)
		}
		check = append(check, BinDir+"/"+n)
	}
	if _, err := r.execIn(ctx, c, nil, append([]string{"chmod", "0755"}, check[1:]...)...); err != nil {
		return err
	}
	out, err := r.execIn(ctx, c, nil, check...)
	if err != nil {
		return err
	}
	for _, n := range names {
		if !slices.Contains(strings.Fields(out), r.sums[n]) {
			return fmt.Errorf("the copy of %s is not the program that was hashed", n)
		}
	}
	return nil
}

// put writes files into a container through the standard input of tar, so that no secret is on a command line or in a
// file on the host. Each is 0600.
func (r *Rig) put(ctx context.Context, c container, files map[string][]byte) error {
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		h := &tar.Header{Name: strings.TrimPrefix(path.Clean(n), "/"), Mode: 0o600, Size: int64(len(files[n])), ModTime: time.Now(), Typeflag: tar.TypeReg}
		if err := w.WriteHeader(h); err != nil {
			return err
		}
		if _, err := w.Write(files[n]); err != nil {
			return err
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	_, err := r.podmanOn(ctx, c.host, &buf, "exec", "-i", c.id, "tar", "-xf", "-", "-C", "/")
	return err
}

func (r *Rig) setupServer(ctx context.Context) error {
	var ip, port string
	if r.cfg.Publish != "" {
		var err error
		if ip, port, err = net.SplitHostPort(r.cfg.Publish); err != nil {
			return err
		}
	} else {
		out, err := r.podman(ctx, nil, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", r.server.id)
		if err != nil {
			return err
		}
		ip, port = strings.TrimSpace(out), strconv.Itoa(serverPort)
	}
	c, err := newCerts(ip, time.Now())
	if err != nil {
		return err
	}
	a, err := newAuthority(r.cfg.Profile.Endpoints)
	if err != nil {
		return err
	}
	r.serverURL = "tls://" + net.JoinHostPort(ip, port)
	owner, _, _ := strings.Cut(r.endpoints[0].Address, ".")
	if err := r.put(ctx, r.server, map[string][]byte{
		serverDir + "/server.conf": a.serverConf, serverDir + "/operator.jwt": a.operatorJWT,
		serverDir + "/cert.pem": c.Cert, serverDir + "/key.pem": c.Key,
		adminIn + "/ca.pem": c.CA, adminIn + "/setup.yaml": setupFile(r.serverURL, owner),
		adminIn + "/mashadmin.creds": a.adminCreds, adminIn + "/sys.creds": a.systemCreds,
		adminIn + "/operator.seed": a.operatorSeed, adminIn + "/account.seed": a.accountSeed,
	}); err != nil {
		return err
	}
	r.logf("starting nats-server at %s", r.serverURL)
	return r.StartServer(ctx)
}

func (r *Rig) setupEndpoints(ctx context.Context) error {
	admin := []string{"HOME=" + adminHome}
	r.logf("mashctl init")
	if _, err := r.execIn(ctx, r.server, admin, "mashctl", "init", "--config", adminIn+"/setup.yaml"); err != nil {
		return fmt.Errorf("mashctl init: %w", err)
	}
	r.logf("making %d endpoints", len(r.endpoints))
	for _, e := range r.endpoints {
		if _, err := r.execIn(ctx, r.server, admin, "mashctl", "endpoint", "create", e.Address, "--out", joinOut+"/"+e.Address+".join"); err != nil {
			return fmt.Errorf("endpoint %s was not made: %w", e.Address, err)
		}
	}
	for m, c := range r.machines {
		var files []string
		for _, e := range r.endpoints {
			if e.Machine == m+1 {
				files = append(files, e.Address+".join")
			}
		}
		if len(files) == 0 {
			continue
		}
		var tarred bytes.Buffer // secrets: from one container to the other through memory only
		if err := r.stream(ctx, nil, &tarred, append([]string{"exec", r.server.id, "tar", "-C", joinOut, "-cf", "-"}, files...)...); err != nil {
			return fmt.Errorf("machine %d: reading its join files: %w", m+1, err)
		}
		if _, err := r.podmanOn(ctx, c.host, &tarred, "exec", "-i", c.id, "tar", "-C", joinDir, "-xf", "-"); err != nil {
			return fmt.Errorf("machine %d: writing its join files: %w", m+1, err)
		}
		args := []string{"sh", "-c", `cd "$1" && shift && for f in "$@"; do mash join "$f" || exit 1; done`, "join", joinDir}
		if _, err := r.execIn(ctx, c, []string{"HOME=" + HomeDir}, append(args, files...)...); err != nil {
			return fmt.Errorf("machine %d: mash join: %w", m+1, err)
		}
		r.logf("machine %d: %d endpoints joined", m+1, len(files))
	}
	return nil
}

// CheckReach asks, on each machine, `mash who` as the first endpoint there: it succeeds only over an encrypted
// connection that the machine's own credentials were let in on.
func (r *Rig) CheckReach(ctx context.Context) error {
	for m, c := range r.machines {
		var addr string
		for _, e := range r.endpoints {
			if e.Machine == m+1 {
				addr = e.Address
				break
			}
		}
		if addr == "" {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := r.execIn(cctx, c, r.EndpointEnv(addr), "mash", "who")
		cancel()
		if err != nil {
			return fmt.Errorf("machine %d does not reach the server: %w", m+1, err)
		}
		r.logf("machine %d reaches the server", m+1)
	}
	return nil
}

// RunID is the id of this rig: it is in the names and the label of everything made.
func (r *Rig) RunID() string { return r.state.RunID }

// ServerURL is the server's address as the machines know it.
func (r *Rig) ServerURL() string { return r.serverURL }

// Endpoints lists the endpoints and the machine of each, as record.Endpoints does.
func (r *Rig) Endpoints() []record.Endpoint { return slices.Clone(r.endpoints) }

// Machines is the machines of this rig for the record.
func (r *Rig) Machines() []record.Machine {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	var out []record.Machine
	for m, c := range r.machines {
		on := host
		if c.host.Name != "" {
			on = c.host.Name
		}
		out = append(out, record.Machine{Number: m + 1, Host: on})
	}
	return out
}
