package testenv

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

func TestStartAndMint(t *testing.T) {
	e := Start(t)
	admin := e.Conn(t, e.AdminCreds)
	js, err := jetstream.New(admin)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := js.AccountInfo(ctx); err != nil {
		t.Fatalf("admin JetStream: %v", err)
	}

	addr, err := sap.NewAddress(e.Owner, "dev", "x")
	if err != nil {
		t.Fatal(err)
	}
	creds, user := e.Mint(t, addr)
	if !strings.HasPrefix(user, "U") {
		t.Fatalf("user %q", user)
	}
	errs := make(chan error, 4)
	nc, err := nats.Connect(e.URL, nats.Timeout(15*time.Second), natsauth.UserCredentials(creds), nats.CustomInboxPrefix(addr.InboxPrefix()),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) { errs <- err }))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if err := nc.Publish("agents.mail."+e.Owner+".dev.x", []byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err := nc.Publish("not.allowed", []byte("no")); err != nil {
		t.Fatal(err)
	}
	nc.Flush()
	select {
	case err := <-errs:
		if !strings.Contains(strings.ToLower(err.Error()), "permissions violation") ||
			!strings.Contains(err.Error(), "not.allowed") {
			t.Fatalf("unexpected async error %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("publishing outside the template must be a permissions violation")
	}
}

func TestRestartKeepsStore(t *testing.T) {
	e := Start(t)
	js, _ := jetstream.New(e.Conn(t, e.AdminCreds))
	ctx := context.Background()
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "s", Subjects: []string{"s.>"}, Storage: jetstream.FileStorage}); err != nil {
		t.Fatal(err)
	}
	url := e.URL
	e.Restart(t)
	if e.URL != url {
		t.Fatalf("restart moved the server: %s -> %s", url, e.URL)
	}
	js2, _ := jetstream.New(e.Conn(t, e.AdminCreds))
	if _, err := js2.Stream(ctx, "s"); err != nil {
		t.Fatalf("stream lost across restart: %v", err)
	}
}

// latePing holds back the PING that nats.go writes right after CONNECT, as a stalled machine holds back the server's
// reading of it.
type latePing struct {
	net.Conn
	held *bool
}

func (c latePing) Write(p []byte) (int, error) {
	if !*c.held && string(p) == "PING\r\n" {
		*c.held = true
		time.Sleep(3 * time.Second) // past nats-server's short first ping, 2 s plus up to 20%
	}
	return c.Conn.Write(p)
}

type latePingDialer struct{ held bool }

func (d *latePingDialer) Dial(network, address string) (net.Conn, error) {
	c, err := net.Dial(network, address)
	if err != nil {
		return nil, err
	}
	return latePing{c, &d.held}, nil
}

// The server must not PING a client before it has answered the client's own first PING: nats.go fails the connect
// with "expected 'PONG', got 'PING'" (#2951).
func TestNoServerPingBeforeTheFirstPong(t *testing.T) {
	e := Start(t)
	d := &latePingDialer{}
	nc, err := nats.Connect(e.URL, natsauth.UserCredentials(e.AdminCreds), nats.SetCustomDialer(d), nats.Timeout(connectTimeout))
	if err != nil {
		t.Fatal(err)
	}
	nc.Close()
	if !d.held {
		t.Fatal("the client's first PING was not held back: the test forced nothing")
	}
}
