package apply

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// TestLookupFullWindowCoversLookupTimeout pins that the full window is no shorter than the time a single Lookup
// waits: a loaded resolver can take longer than appliedWindow to answer (#1522).
func TestLookupFullWindowCoversLookupTimeout(t *testing.T) {
	if lookupFullWindow < lookupTimeout || lookupFullWindow < appliedWindow {
		t.Fatalf("lookupFullWindow %v is shorter than lookupTimeout %v or appliedWindow %v", lookupFullWindow, lookupTimeout, appliedWindow)
	}
}

// TestLookupAllFullWindowSlowReply answers the lookup 2.5 s after the request (past appliedWindow) from a plain
// in-process nats-server. LookupAll with LookupFullWindow returns the reply; with the 2 s window it was the no-answer
// error. The call runs the whole window, about lookupFullWindow.
func TestLookupAllFullWindowSlowReply(t *testing.T) {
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
	const acct = "AACCT"
	if _, err := nc.Subscribe(fmt.Sprintf(lookupSubject, acct), func(m *nats.Msg) {
		time.Sleep(appliedWindow + 500*time.Millisecond)
		_ = m.Respond([]byte("slow-jwt"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	got, err := NATS{Conn: nc}.LookupAll(context.Background(), acct, LookupFullWindow)
	if err != nil || len(got) != 1 || got[0] != "slow-jwt" {
		t.Fatalf("got %q, %v; want the one slow reply", got, err)
	}
}
