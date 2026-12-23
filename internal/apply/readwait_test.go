package apply

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// TestReadWait pins NATS.ReadWait on both full-window collections, against a plain in-process nats-server with one
// responder: with ReadWait set, a first reply later than ReadWait is still waited for and ends the collection, and an
// earlier reply ends it at ReadWait; with ReadWait zero the collection takes its whole window.
func TestReadWait(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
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

	const wait, late = 200 * time.Millisecond, 700 * time.Millisecond
	answer := func(subject string, after time.Duration, reply string) {
		t.Helper()
		if _, err := nc.Subscribe(subject, func(m *nats.Msg) {
			time.AfterFunc(after, func() { _ = m.Respond([]byte(reply)) })
		}); err != nil {
			t.Fatal(err)
		}
	}
	const info = `{"server":{"id":"SID","name":"s1"},"data":{"jwt":"a-jwt"}}`
	for acct, after := range map[string]time.Duration{"ALATE": late, "ASOON": 0} {
		answer(fmt.Sprintf(lookupSubject, acct), after, "a-jwt")
		answer(fmt.Sprintf(infoSubject, acct), after, info)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}

	for _, read := range []struct {
		name   string
		window time.Duration
		got    func(n NATS, acct string) (int, error)
	}{
		{"LookupAll", lookupFullWindow, func(n NATS, acct string) (int, error) {
			got, err := n.LookupAll(context.Background(), acct, LookupFullWindow)
			return len(got), err
		}},
		{"AppliedAll", appliedWindow, func(n NATS, acct string) (int, error) {
			got, err := n.AppliedAll(context.Background(), acct)
			return len(got), err
		}},
	} {
		for _, c := range []struct {
			name       string
			acct       string
			readWait   time.Duration
			least, max time.Duration // max 0: not bounded, so that a loaded machine does not fail the run
		}{
			{"late first reply", "ALATE", wait, late, read.window},
			{"early reply", "ASOON", wait, wait, read.window},
			{"zero", "ASOON", 0, read.window, 0},
		} {
			t.Run(read.name+"/"+c.name, func(t *testing.T) {
				start := time.Now()
				n, err := read.got(NATS{Conn: nc, ReadWait: c.readWait}, c.acct)
				took := time.Since(start)
				if err != nil || n != 1 {
					t.Fatalf("%d replies, %v; want the one reply", n, err)
				}
				if took < c.least || c.max > 0 && took >= c.max {
					t.Errorf("took %v; want at least %v and under %v", took, c.least, c.max)
				}
			})
		}
	}
}
