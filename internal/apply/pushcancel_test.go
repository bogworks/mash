package apply

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// silentServer is a server that answers so many pings, the connect's own first, and nothing else.
func silentServer(t *testing.T, pongs int) *nats.Conn {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.WriteString(c, "INFO {\"max_payload\":1048576}\r\n")
		for s := bufio.NewScanner(c); s.Scan(); {
			if pongs > 0 && strings.HasPrefix(s.Text(), "PING") {
				pongs--
				_, _ = io.WriteString(c, "PONG\r\n")
			}
		}
	}()
	nc, err := nats.Connect("nats://"+l.Addr().String(), nats.NoReconnect())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// Push ends when its context does, in the flush and in both waits for an answer; a wait that runs out by itself has the
// outcome it always had.
func TestPushStopsWhenTheContextIsCancelled(t *testing.T) {
	for _, c := range []struct {
		name   string
		pongs  int
		expect []string
	}{
		{"in the flush", 1, []string{"s1"}},
		{"waiting for a known server", 2, []string{"s1"}},
		{"waiting for any server", 2, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			nc := silentServer(t, c.pongs)
			ctx, cancel := context.WithCancel(context.Background()) // no deadline
			defer cancel()
			time.AfterFunc(200*time.Millisecond, cancel)
			start := time.Now()
			acks, err := NATS{Conn: nc, AckWait: 20 * time.Second}.Push(ctx, "tok", c.expect)
			if !errors.Is(err, context.Canceled) || len(acks) != 0 {
				t.Errorf("answers %+v, error %v; want context.Canceled", acks, err)
			}
			if took := time.Since(start); took >= pushTimeout/2 {
				t.Errorf("took %v", took)
			}
		})
	}
	acks, err := NATS{Conn: silentServer(t, 2), AckWait: 200 * time.Millisecond}.Push(context.Background(), "tok", []string{"s1"})
	if err != nil || len(acks) != 0 {
		t.Errorf("a wait that ran out: answers %+v, error %v", acks, err)
	}
	if _, err = (NATS{Conn: silentServer(t, 2)}).Push(context.Background(), "tok", nil); err == nil || err.Error() != "no server answered the claims update in time" {
		t.Errorf("a wait for any server that ran out: %v", err)
	}
}
