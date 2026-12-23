//go:build e2e

package policye2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
)

// The setup of the addendum: owner acme with groups dev and ops, and a second owner globex in the same account.
const (
	design = "acme.dev.design"
	build  = "acme.dev.build"
	deploy = "acme.ops.deploy"
	ann    = "globex.dev.ann"
)

var (
	acmeEndpoints = []string{design, build, deploy}
	allEndpoints  = []string{design, build, deploy, ann}
)

// deployment is one real NATS server in operator mode with a full resolver (made by scripts/mash-local-nats-setup.sh and
// mashctl init), the four endpoints of the setup, and the host the endpoints run on.
type deployment struct {
	name string
	dir  string // on this host
	nats string // the NATS server's directory
	mash string // MASH_CONFIG_DIR of the administrator (this host)
	url  string // the server URL as the endpoints use it
	ca   string // the CA file on this host

	bin     string // first on the admin PATH and the source of the endpoint host's mash (default cfg.Bin)
	ep      host   // where the endpoints run
	epDir   string // the endpoint host's directory for this deployment
	epCA    string
	epMash  string // mash binary on the endpoint host
	epPMig  string // policymigrate binary on the endpoint host
	epCfg   string // the endpoints' config directory on the endpoint host
	tunnel  *exec.Cmd
	account string

	later    func(func()) // registers what to do when the deployment is done with
	mu       sync.Mutex
	serves   map[string]*serveProc
	migrated bool
	drv      *driver
}

func (d *deployment) adminEnv() []string {
	return []string{"PATH=" + d.bin + ":" + cfg.Bin + ":" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "MASH_CONFIG_DIR=" + d.mash, "MASH_STATE_DIR=" + d.mash + "-state"}
}

// keyDir is the key folder that the administrator's mashctl uses (c is loadConfig's).
func (d *deployment) keyDir(c config.Config) (string, error) {
	env := map[string]string{}
	for _, kv := range d.adminEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return ctlkeys.DirFor(c, func(k string) string { // the child inherits this process's environment, the list overrides it
		if v, ok := env[k]; ok {
			return v
		}
		return os.Getenv(k)
	})
}

// admin runs a command of the administrator on this host.
func (d *deployment) admin(ctx context.Context, args ...string) result {
	return host{name: "mash-a"}.run(ctx, d.adminEnv(), args...)
}

var portRE = regexp.MustCompile(`servers: \[(?:tls|nats)://[^:\]]+:(\d+)\]`)

// newDeployment makes the server and the endpoints. t's cleanup stops what it started.
func newDeployment(t *testing.T, name string, later func(func())) *deployment {
	t.Helper()
	return newDeploymentBin(t, name, later, cfg.Bin)
}

// newDeploymentBin is newDeployment with the mash and mashctl found in bin first (a released build, for the upgrade test).
func newDeploymentBin(t *testing.T, name string, later func(func()), bin string) *deployment {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	d := &deployment{name: name, bin: bin, serves: map[string]*serveProc{}, later: later}
	d.dir = filepath.Join(cfg.Work, name)
	d.nats = filepath.Join(d.dir, "nats")
	d.mash = filepath.Join(d.dir, "mashcfg")
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if cfg.EndpointSSH != "" {
		d.ep = host{name: "mash-b", ssh: cfg.EndpointSSH}
	} else {
		d.ep = host{name: "mash-b(local)"}
	}
	d.epDir = filepath.Join(endpointSetup(t), name)
	d.epCfg = filepath.Join(d.epDir, "cfg")
	d.epCA = filepath.Join(d.epDir, "ca.pem")
	d.epMash = filepath.Join(d.epDir, "bin", "mash")
	d.epPMig = filepath.Join(d.epDir, "bin", "policymigrate")

	note("\n### deployment %s\n", name)
	r := d.admin(ctx, cfg.SetupScript, "--dir", d.nats, "--owner", "acme")
	if r.RC != 0 || !strings.Contains(r.Out, "started: nats-server") {
		t.Fatalf("the setup script did not start the server (exit %d)", r.RC)
	}
	later(func() {
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		d.admin(c, cfg.SetupScript, "--dir", d.nats, "--stop")
	})
	yaml, err := os.ReadFile(filepath.Join(d.nats, "mash-setup.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := portRE.FindStringSubmatch(string(yaml))
	if m == nil {
		t.Fatalf("no server address in mash-setup.yaml")
	}
	port := m[1]
	d.url = "tls://127.0.0.1:" + port
	d.ca = filepath.Join(d.nats, "ca.pem")
	step(t, "nats-server is on 127.0.0.1:%s (port 4222 and any other server are left alone)", port)

	if r := d.admin(ctx, "mashctl", "init", "--config", filepath.Join(d.nats, "mash-setup.yaml")); r.RC != 0 {
		t.Fatalf("mashctl init failed")
	}
	for _, a := range allEndpoints {
		if r := d.admin(ctx, "mashctl", "endpoint", "create", a); r.RC != 0 || !strings.Contains(flat(r.Out), "Created endpoint "+a) {
			t.Fatalf("mashctl endpoint create %s failed", a)
		}
	}

	// The endpoint host: binaries, the CA, the credentials.
	if err := d.ep.putFile(ctx, filepath.Join(d.bin, "mash"), d.epMash, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.ep.putFile(ctx, filepath.Join(cfg.Bin, "policymigrate"), d.epPMig, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.ep.putFile(ctx, d.ca, d.epCA, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, a := range allEndpoints {
		if err := d.ep.putFile(ctx, filepath.Join(d.mash, a+".creds"), d.epCreds(a), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !d.ep.local() {
		d.openTunnel(t, port)
	}
	if r := d.ep.run(ctx, nil, d.epMash, "version"); r.RC != 0 {
		t.Fatalf("mash does not run on the endpoint host")
	}
	later(d.stopAll)
	return d
}

// epCreds is where an endpoint's creds file is on the endpoint host.
func (d *deployment) epCreds(addr string) string { return filepath.Join(d.epCfg, addr+".creds") }

// openTunnel lets the endpoint host reach the server, which listens on 127.0.0.1 only: a reverse ssh forward of the
// same port. The server's certificate is for 127.0.0.1, so the endpoints connect to tls://127.0.0.1:PORT on their host.
func (d *deployment) openTunnel(t *testing.T, port string) {
	t.Helper()
	spec := fmt.Sprintf("127.0.0.1:%s:127.0.0.1:%s", port, port)
	c := exec.Command("ssh", append(append([]string{}, sshOpts...), "-o", "ExitOnForwardFailure=yes", "-N", "-R", spec, d.ep.ssh)...)
	if err := c.Start(); err != nil {
		t.Fatalf("ssh tunnel: %v", err)
	}
	d.tunnel = c
	recordCommand("ssh -N -R "+spec+" "+d.ep.name, "started (pid "+fmt.Sprint(c.Process.Pid)+")", 0)
	time.Sleep(2 * time.Second)
	if c.ProcessState != nil {
		t.Fatalf("the ssh tunnel to the endpoint host did not stay up")
	}
}

// epEnv is the environment of a mash command on the endpoint host.
func (d *deployment) epEnv() []string {
	return []string{"MASH_CONFIG_DIR=" + d.epCfg, "MASH_STATE_DIR=" + d.epDir + "/state", "PATH=" + env("E2E_ENDPOINT_PATH", "/usr/local/bin:/usr/bin:/bin"), "HOME=" + homeOn(d.ep)}
}

func homeOn(h host) string {
	if h.local() {
		return os.Getenv("HOME")
	}
	return epHome // read from the endpoint host by endpointSetup, which runs before any deployment uses it
}

// mashArgs are the flags every mash command of an endpoint carries.
func (d *deployment) mashArgs(addr string) []string {
	return []string{"--endpoint", addr, "--server", d.url, "--ca", d.epCA, "--creds", d.epCreds(addr), "--config-dir", d.epCfg}
}

// mash runs `mash <verb> args...` as addr on the endpoint host.
func (d *deployment) mash_(ctx context.Context, addr string, verb string, args ...string) result {
	a := append([]string{d.epMash, verb}, args...)
	a = append(a, d.mashArgs(addr)...)
	return d.ep.run(ctx, d.epEnv(), a...)
}

// startServe starts the endpoint's mash serve (a real endpoint, online, receiving mail and prompts) once.
func (d *deployment) startServe(ctx context.Context, t *testing.T, addr string) *serveProc {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if p := d.serves[addr]; p != nil && p.alive() {
		return p
	}
	p, err := d.ep.startServe(ctx, d.epEnv(), d.epMash, addr, d.mashArgs(addr)[2:]...)
	if err != nil {
		t.Fatalf("start serve %s: %v", addr, err)
	}
	d.serves[addr] = p
	return p
}

func (d *deployment) stopServe(addr string) {
	d.mu.Lock()
	p := d.serves[addr]
	delete(d.serves, addr)
	d.mu.Unlock()
	if p != nil {
		p.stop()
	}
}

// stopAll stops every serve and the tunnel this deployment started, by their recorded processes.
func (d *deployment) stopAll() {
	d.mu.Lock()
	ps := d.serves
	d.serves = map[string]*serveProc{}
	d.mu.Unlock()
	for _, p := range ps {
		p.stop()
	}
	if d.tunnel != nil && d.tunnel.Process != nil {
		_ = d.tunnel.Process.Signal(syscall.SIGTERM)
		_ = d.tunnel.Wait()
	}
}

// credsClaims decodes the user claims of a creds file's JWT (no seed is read out).
func credsClaims(raw []byte) (*jwt.UserClaims, error) {
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return nil, err
	}
	return jwt.DecodeUserClaims(tok)
}

// The child inherits this process's environment, so a MASH_KEYS_DIR set here moves its key folder.
func TestKeyDirFollowsAdminEnvironment(t *testing.T) {
	want := t.TempDir()
	t.Setenv("MASH_KEYS_DIR", want)
	d := &deployment{mash: t.TempDir()}
	c, err := d.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.keyDir(c); err != nil || got != want {
		t.Fatalf("key folder %q, %v; want %q", got, err, want)
	}
}
