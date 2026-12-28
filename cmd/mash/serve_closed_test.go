package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// errProxy is a TCP relay to the server that can put a line of its own on what the clients connected so far read.
type errProxy struct {
	l     net.Listener
	mu    sync.Mutex // one write at a time to a client
	conns []net.Conn
}

func startErrProxy(t *testing.T, server string) *errProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &errProxy{l: l}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", strings.TrimPrefix(server, "nats://"))
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
			go func() {
				b := make([]byte, 32<<10)
				for {
					n, err := s.Read(b)
					if n > 0 {
						p.mu.Lock()
						_, werr := c.Write(b[:n])
						p.mu.Unlock()
						if werr != nil {
							break
						}
					}
					if err != nil {
						break
					}
				}
				_ = c.Close()
			}()
		}
	}()
	return p
}

// dials is how many connections the relay has taken.
func (p *errProxy) dials() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.conns)
}

func (p *errProxy) inject(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_, _ = c.Write([]byte(line))
	}
}

// #3240: an error from the server that the NATS client does not know closes the connection for good. serve logs it
// once, and status says that the session must be restarted instead of "ready, online".
func TestServeSaysWhenItsConnectionIsClosedForGood(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = file
	t.Cleanup(func() { os.Stderr = was; _ = file.Close() })
	w := newWorld(t, "a")
	p := startErrProxy(t, w.e.URL)
	s := startServe(t, strictEnv(w, "a", map[string]string{"MASH_SERVER": "nats://" + p.l.Addr().String()}))
	s.initialize(t)
	s.tools(t) // the start-up (spool, registration) runs once the client has listed the tools
	id := 10
	status := func() (bool, string) {
		id++
		r := s.call(t, id, "status", `{}`)
		return r["isError"] == true, resultText(r)
	}
	await := func(want string, failed bool) {
		t.Helper()
		for deadline := time.Now().Add(testWait); ; time.Sleep(200 * time.Millisecond) {
			f, txt := status()
			if f == failed && strings.Contains(txt, want) {
				// doctor says nothing of a closed connection, so status does not send anybody there
				if failed && strings.Contains(txt, "hint:") {
					t.Errorf("status has a hint: %q", txt)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("status: error=%v %q, want %q", f, txt, want)
			}
		}
	}
	await("ready, online", false)
	time.Sleep(3 * time.Second) // let the start-up finish: a close during it ends serve, as before
	p.inject("-ERR 'Some Error The Client Does Not Know'\r\n")
	await("not ready: the connection to the server is closed; restart this session", true)
	raw, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), "mash: nats: the connection is closed"); n != 1 {
		t.Errorf("%d lines about the close, want 1:\n%s", n, raw)
	}
}
