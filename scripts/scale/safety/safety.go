// Package safety is what the scale run's safety tests are made of: an operator
// configuration that must never be read (REQ-006), and a container the run did
// not make and must never remove (REQ-007, INV-002).
package safety

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/bogworks/mash/scripts/scale/rig"
	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// Listener counts connections and closes each at once.
type Listener struct {
	l net.Listener
	n atomic.Int64
}

// Listen starts counting on a free port of an address of this host that a
// container can dial too: its loopback is not one.
func Listen() (*Listener, error) {
	host, err := hostAddress()
	if err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return nil, err
	}
	c := &Listener{l: l}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			c.n.Add(1)
			conn.Close()
		}
	}()
	return c, nil
}

// hostAddress is an IPv4 address of this host, a private or overlay one before
// a public one.
func hostAddress() (string, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}
	overlay, public := netip.MustParsePrefix("100.64.0.0/10"), ""
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil || !p.Addr().Is4() || !p.Addr().IsGlobalUnicast() {
			continue
		}
		if ip := p.Addr(); ip.IsPrivate() || overlay.Contains(ip) {
			return ip.String(), nil
		}
		public = p.Addr().String()
	}
	if public == "" {
		return "", errors.New("safety: no address but the loopback")
	}
	return public, nil
}

// Addr is host:port.
func (c *Listener) Addr() string { return c.l.Addr().String() }

// Count is how many connections came.
func (c *Listener) Count() int { return int(c.n.Load()) }

// Reset forgets the connections so far.
func (c *Listener) Reset() { c.n.Store(0) }

// Close stops counting.
func (c *Listener) Close() error { return c.l.Close() }

// Poison writes under dir an operator's home whose mash settings and keys point
// at addr, and returns the variables that lead there. The keys are made here
// and open nothing.
func Poison(dir, addr string) (map[string]string, error) {
	home := filepath.Join(dir, "home")
	conf := filepath.Join(home, ".config", "mash")
	if err := os.MkdirAll(conf, 0o700); err != nil {
		return nil, err
	}
	creds, err := throwawayCreds()
	if err != nil {
		return nil, err
	}
	server, keys := "nats://"+addr, filepath.Join(conf, "poison.creds")
	settings, err := json.Marshal(map[string]string{"servers": server, "endpoint": "alice.g1.poison",
		"creds": keys, "admin_creds": keys})
	if err != nil {
		return nil, err
	}
	for name, data := range map[string][]byte{"config.json": settings, "poison.creds": creds} {
		if err := os.WriteFile(filepath.Join(conf, name), data, 0o600); err != nil {
			return nil, err
		}
	}
	return map[string]string{
		"HOME":                                  home,
		"XDG_CONFIG_HOME":                       filepath.Join(home, ".config"),
		"MASH_CONFIG_DIR":                       conf,
		"MASH_SERVER":                           server,
		"MASH_ENDPOINT":                         "alice.g1.poison",
		"MASH_CREDS":                            keys,
		"MASH_ADMIN_CREDS":                      keys,
		"MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION": "1",
	}, nil
}

func throwawayCreds() ([]byte, error) {
	account, err := nkeys.CreateAccount()
	if err != nil {
		return nil, err
	}
	user, err := nkeys.CreateUser()
	if err != nil {
		return nil, err
	}
	public, err := user.PublicKey()
	if err != nil {
		return nil, err
	}
	seed, err := user.Seed()
	if err != nil {
		return nil, err
	}
	token, err := jwt.NewUserClaims(public).Encode(account)
	if err != nil {
		return nil, err
	}
	return jwt.FormatUserConfig(token, seed)
}

// Bystander is a container that is not the run's.
type Bystander struct{ Runtime, ID string }

// command runs the runtime with what the rig gives it, so that both ask the
// same one.
func command(ctx context.Context, runtime string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, runtime, args...)
	cmd.Env = rig.RuntimeEnv()
	return cmd
}

// StartBystander starts one from image; runtime is podman or docker.
func StartBystander(ctx context.Context, runtime, image string) (*Bystander, error) {
	out, err := command(ctx, runtime, "run", "-d", "--rm", "--init", "--network=none",
		"--memory=8g", "--memory-swap=8g", "--cpus=0.5", image, "sleep", "3600").Output()
	if err != nil {
		return nil, fmt.Errorf("%s run: %w", runtime, err)
	}
	return &Bystander{Runtime: runtime, ID: strings.TrimSpace(string(out))}, nil
}

// Running says whether it still runs.
func (b *Bystander) Running(ctx context.Context) (bool, error) {
	out, err := command(ctx, b.Runtime, "inspect", "-f", "{{.State.Running}}", b.ID).Output()
	if err != nil {
		return false, fmt.Errorf("%s inspect %s: %w", b.Runtime, b.ID, err)
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

// Remove removes it, by its id.
func (b *Bystander) Remove(ctx context.Context) error {
	return command(ctx, b.Runtime, "rm", "-f", b.ID).Run()
}
