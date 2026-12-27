package endpoint

import (
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// pausing is a proxy that, once held, keeps what the client sends until it is resumed.
type pausing struct {
	url     string
	held    atomic.Bool
	resumed chan struct{}
	resume  func() // safe to call more than once
}

func newPausing(t *testing.T, url string) *pausing {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &pausing{url: "nats://" + ln.Addr().String(), resumed: make(chan struct{})}
	p.resume = sync.OnceFunc(func() { close(p.resumed) })
	var mu sync.Mutex
	var conns []net.Conn
	done := false
	t.Cleanup(func() {
		p.resume()
		mu.Lock()
		defer mu.Unlock()
		done = true
		_ = ln.Close()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
			if err != nil {
				_ = c.Close()
				continue
			}
			mu.Lock()
			if done {
				_, _ = c.Close(), s.Close()
			}
			conns = append(conns, c, s)
			mu.Unlock()
			go func() { _, _ = io.Copy(c, s); _ = c.Close() }()
			go p.forward(c, s)
		}
	}()
	return p
}

// forward passes on what the client sends. It asks after each read, so what is read after hold stays here.
func (p *pausing) forward(c, s net.Conn) {
	defer func() { _, _ = c.Close(), s.Close() }()
	b := make([]byte, 32<<10)
	for {
		n, err := c.Read(b)
		if p.held.Load() {
			<-p.resumed
		}
		if _, werr := s.Write(b[:n]); err != nil || werr != nil {
			return
		}
	}
}

func (p *pausing) hold() { p.held.Store(true) }
