package apply

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// Push ends when every listed server has answered; with Late it collects that much longer, so that an answer that comes
// after them is seen, with the ID of its server.
func TestPushCollectsALateAnswer(t *testing.T) {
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
	const gap = 300 * time.Millisecond
	if _, err := nc.Subscribe(updateSubject, func(m *nats.Msg) {
		_ = m.Respond([]byte(`{"server":{"id":"ID1","name":"s1"},"data":{"code":200}}`))
		time.AfterFunc(gap, func() { _ = m.Respond([]byte(`{"server":{"id":"ID2","name":"s1"},"data":{"code":200}}`)) })
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		late time.Duration
		ids  []string
	}{
		{"without Late", 0, []string{"ID1"}},
		{"with Late", 5 * gap, []string{"ID1", "ID2"}},
	} {
		start := time.Now()
		acks, err := NATS{Conn: nc, Late: c.late, AckWait: 20 * time.Second}.Push(context.Background(), "tok", []string{"s1"})
		took := time.Since(start)
		if err != nil || len(acks) != len(c.ids) {
			t.Fatalf("%s: %+v, %v", c.name, acks, err)
		}
		for i, id := range c.ids {
			if acks[i].ID != id || acks[i].Server != "s1" || !acks[i].OK() {
				t.Errorf("%s: answer %d is %+v, want ID %s", c.name, i, acks[i], id)
			}
		}
		if took < c.late || took > 10*time.Second {
			t.Errorf("%s: took %s", c.name, took)
		}
	}
}

// A connection that fails while Push collects is an error, with the answers that came before it: the list may be short.
func TestPushReturnsAConnectionFailure(t *testing.T) {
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
	if _, err := nc.Subscribe(updateSubject, func(m *nats.Msg) {
		_ = m.Respond([]byte(`{"server":{"id":"ID1","name":"s1"},"data":{"code":200}}`))
		time.AfterFunc(300*time.Millisecond, nc.Close)
	}); err != nil {
		t.Fatal(err)
	}
	acks, err := NATS{Conn: nc, Late: 20 * time.Second, AckWait: 20 * time.Second}.Push(context.Background(), "tok", []string{"s1"})
	if err == nil || errors.Is(err, nats.ErrTimeout) || len(acks) != 1 || acks[0].ID != "ID1" {
		t.Fatalf("answers %+v, err %v", acks, err)
	}
}
