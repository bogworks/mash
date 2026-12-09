//go:build e2e

package policye2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// secondServer is a second real nats-server of a deployment: a member of the first one's cluster without JetStream (a
// two-member JetStream group has no quorum with one down, so JetStream stays on server 1). It has the same operator,
// system account, preloaded accounts and TLS certificate, and its own full resolver directory.
type secondServer struct {
	d    *deployment
	dir  string
	conf string
	port string
	cmd  *exec.Cmd // the process this test started and recorded; nil when stopped
	log  *os.File
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, p, _ := net.SplitHostPort(l.Addr().String())
	return p
}

var (
	listenRE    = regexp.MustCompile(`(?m)^listen: 127\.0\.0\.1:\d+$`)
	serverNameR = regexp.MustCompile(`(?m)^server_name: .*$`)
	jetstreamRE = regexp.MustCompile(`(?s)jetstream \{.*?\n\}\n`)
)

// withSecondServer returns the beforeInit step of newDeploymentWith: it clusters server 1 with a new server 2 (restarting
// server 1 by the setup script's --stop and --start), and puts both URLs in mash-setup.yaml, so mashctl init writes them
// into the configuration mashctl uses. Server 2 is started here (the test stops and restarts it); *out receives it.
func withSecondServer(t *testing.T, out **secondServer) func(*deployment) {
	return func(d *deployment) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		s := &secondServer{d: d, dir: filepath.Join(d.dir, "nats2"), port: freePort(t)}
		s.conf = filepath.Join(s.dir, "server.conf")
		if err := os.MkdirAll(filepath.Join(s.dir, "resolver"), 0o700); err != nil {
			t.Fatal(err)
		}
		conf1 := filepath.Join(d.nats, "server.conf")
		c1 := mustRead(t, conf1)
		port1 := portRE.FindStringSubmatch(mustRead(t, filepath.Join(d.nats, "mash-setup.yaml")))[1]
		route1, route2 := freePort(t), freePort(t)
		cluster := func(listen, route string) string {
			r := ""
			if route != "" {
				r = fmt.Sprintf("  routes: [nats://127.0.0.1:%s]\n", route)
			}
			return fmt.Sprintf("cluster {\n  name: mashc\n  listen: 127.0.0.1:%s\n%s}\n", listen, r)
		}
		// server 2: server 1's file without JetStream, with its own port, name, resolver directory and a route to server 1
		c2 := listenRE.ReplaceAllString(c1, "listen: 127.0.0.1:"+s.port)
		c2 = serverNameR.ReplaceAllString(c2, "server_name: mash-local-2")
		c2 = jetstreamRE.ReplaceAllString(c2, "")
		c2 = strings.Replace(c2, `dir: "`+d.nats+`/resolver"`, `dir: "`+filepath.Join(s.dir, "resolver")+`"`, 1)
		if strings.Contains(c2, "jetstream") || !strings.Contains(c2, s.dir) || !strings.Contains(c2, "resolver_preload") {
			t.Fatalf("server 2 configuration was not made as expected")
		}
		c2 += cluster(route2, route1)
		if err := os.WriteFile(s.conf, []byte(c2), 0o600); err != nil {
			t.Fatal(err)
		}
		// server 1: its file plus a cluster block that listens for routes but configures none: with a route to a server
		// that has no JetStream, server 1 would wait for a second JetStream peer for its meta group; server 2 routes to it
		if r := d.admin(ctx, cfg.SetupScript, "--dir", d.nats, "--stop"); r.RC != 0 {
			t.Fatalf("stopping server 1 failed")
		}
		if err := os.WriteFile(conf1, []byte(c1+cluster(route1, "")), 0o600); err != nil {
			t.Fatal(err)
		}
		if r := d.admin(ctx, cfg.SetupScript, "--dir", d.nats, "--start"); r.RC != 0 {
			t.Fatalf("restarting server 1 with the cluster block failed")
		}
		// mashctl's configuration names both servers
		y := filepath.Join(d.nats, "mash-setup.yaml")
		old := "servers: [tls://127.0.0.1:" + port1 + "]"
		both := "servers: [tls://127.0.0.1:" + port1 + ", tls://127.0.0.1:" + s.port + "]"
		ys := mustRead(t, y)
		if !strings.Contains(ys, old) {
			t.Fatalf("mash-setup.yaml has no servers line to change")
		}
		if err := os.WriteFile(y, []byte(strings.Replace(ys, old, both, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		note("server 2 (no JetStream, cluster route to server 1) is made in %s, port %s; mash-setup.yaml names both servers", s.dir, s.port)
		t.Cleanup(s.stop)
		*out = s
		s.start(t) // up before init, so the accounts init pushes reach both servers
	}
}

// tailOf is the last n lines of a file, for the receipt.
func tailOf(p string, n int) string {
	b, _ := os.ReadFile(p)
	l := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// start runs nats-server for server 2 and waits until it answers a TLS handshake on its port. The pid is recorded.
func (s *secondServer) start(t *testing.T) {
	t.Helper()
	lf, err := os.OpenFile(filepath.Join(s.dir, "server.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(filepath.Join(cfg.Bin, "nats-server"), "-c", s.conf)
	c.Stdout, c.Stderr = lf, lf
	if err := c.Start(); err != nil {
		t.Fatalf("start server 2: %v", err)
	}
	s.cmd, s.log = c, lf
	recordCommand("nats-server -c "+s.conf+"   (server 2, kept running)", fmt.Sprintf("started (pid %d)", c.Process.Pid), 0)
	// a NATS server speaks first: its INFO line comes before the TLS upgrade
	for i := 0; i < 60; i++ {
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+s.port, time.Second)
		if err == nil {
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			buf := make([]byte, 5)
			n, _ := io.ReadFull(conn, buf)
			conn.Close()
			if string(buf[:n]) == "INFO " {
				step(t, "server 2 answers on 127.0.0.1:%s (pid %d)", s.port, c.Process.Pid)
				return
			}
		}
		time.Sleep(time.Second)
	}
	note("server 2 log (last lines):\n```\n%s\n```", tailOf(filepath.Join(s.dir, "server.log"), 25))
	t.Fatalf("server 2 did not answer on port %s", s.port)
}

// stop ends the process this test recorded, by its pid (SIGTERM), and waits for it.
func (s *secondServer) stop() {
	if s.cmd == nil {
		return
	}
	c := s.cmd
	s.cmd = nil
	pid := c.Process.Pid
	_ = c.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		_ = c.Process.Kill()
		<-done
	}
	_ = s.log.Close()
	recordCommand(fmt.Sprintf("kill -TERM %d   (server 2)", pid), "stopped", 0)
}
