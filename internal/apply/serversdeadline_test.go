package apply

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// pingResponder starts an in-process nats-server whose answer to the server ping is reply; "" answers nothing.
func pingResponder(t *testing.T, reply string) *nats.Conn {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true, NoSystemAccount: true})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats-server did not start")
	}
	nc, err := nats.Connect(srv.ClientURL(), nats.NoReconnect())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	if _, err := nc.Subscribe(pingSubject, func(m *nats.Msg) {
		if reply != "" {
			_ = m.Respond([]byte(reply))
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	return nc
}

func TestServersStopsAtTheContextDeadline(t *testing.T) {
	const member = `{"server":{"name":"s1","id":"S1","cluster":"c"}}`
	// max is less than the ping takes when its reads ignore the deadline: pingFirst with no reply, and pingTotal with one
	// server of two. The bounds are wide, so that a busy machine does not miss them.
	for _, c := range []struct {
		name, reply   string
		inventory     int
		deadline, max time.Duration
		want          []string // the partial set returned with the error
	}{
		{"no reply", "", 1, 200 * time.Millisecond, pingFirst, nil},
		{"one of two servers", member, 2, time.Second, 2 * time.Second, []string{"s1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			nc := pingResponder(t, c.reply)
			ctx, cancel := context.WithTimeout(context.Background(), c.deadline)
			defer cancel()
			start := time.Now()
			set, err := NATS{Conn: nc, Inventory: c.inventory}.Servers(ctx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("set %v, error %v; want the context's deadline error", set.Names, err)
			}
			if took := time.Since(start); took >= c.max {
				t.Fatalf("took %v, want less than %v", took, c.max)
			}
			if !slices.Equal(set.Names, c.want) {
				t.Fatalf("set %v, want %v", set.Names, c.want)
			}
		})
	}
}

func TestServersStopsWhenTheContextIsCancelled(t *testing.T) {
	nc := pingResponder(t, "")
	ctx, cancel := context.WithCancel(context.Background()) // no deadline
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	if _, err := (NATS{Conn: nc}).Servers(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v; want context.Canceled", err)
	}
	if took := time.Since(start); took >= pingFirst {
		t.Fatalf("took %v, want less than %v", took, pingFirst)
	}
}

// A set that is already complete is returned without an error, with or without a deadline.
func TestServersReturnsACompleteSet(t *testing.T) {
	nc := pingResponder(t, `{"server":{"name":"s1","id":"S1"}}`)
	check := func(name string, ctx context.Context) {
		t.Helper()
		set, err := NATS{Conn: nc}.Servers(ctx)
		if err != nil || len(set.Names) != 1 {
			t.Fatalf("%s: set %v, error %v; want s1 and no error", name, set.Names, err)
		}
	}
	short, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond) // ends before the quiet wait does
	defer cancel()
	check("cut short", short)
	check("no deadline", context.Background())
}

// A server that stops answering after the connect leaves the flush waiting: the deadline ends it.
func TestServersFlushStopsAtTheContextDeadline(t *testing.T) {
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
		answered := false
		for s := bufio.NewScanner(c); s.Scan(); {
			if !answered && strings.HasPrefix(s.Text(), "PING") {
				answered = true // the connect's own ping, and no other
				_, _ = io.WriteString(c, "PONG\r\n")
			}
		}
	}()
	nc, err := nats.Connect("nats://"+l.Addr().String(), nats.NoReconnect())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := (NATS{Conn: nc}).Servers(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v; want the context's deadline error", err)
	}
	if took := time.Since(start); took >= pingFlush/2 {
		t.Fatalf("took %v", took)
	}
}
