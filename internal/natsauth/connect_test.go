package natsauth

import (
	"bufio"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// fakeServer greets each client as a NATS server does, reads its CONNECT, sends answer and closes the connection.
func fakeServer(t *testing.T, answer string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = c.Write([]byte(`INFO {"server_id":"x","version":"2.12.0","proto":1,"max_payload":1048576,"nonce":"abcdefghijklmno"}` + "\r\n"))
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if strings.HasPrefix(line, "PING") {
						_, _ = c.Write([]byte(answer))
						return
					}
				}
			}()
		}
	}()
	return "nats://" + l.Addr().String()
}

// In a list with a server that is down, the answer of the other is returned in either order, and only an answer it gave:
// a server that hangs up without one refused nothing.
func TestConnectReturnsTheAnswerOfTheServerThatIsUp(t *testing.T) {
	const down = "nats://127.0.0.1:1"
	refuses, hangsUp := fakeServer(t, "-ERR 'Authorization Violation'\r\n"), fakeServer(t, "")
	for _, c := range []struct {
		name, list string
		refused    bool
	}{
		{"refuses, down", refuses + "," + down, true},
		{"down, refuses", down + "," + refuses, true},
		{"hangs up, down", hangsUp + "," + down, false},
		{"down, hangs up", down + "," + hangsUp, false},
		{"down, down", down + "," + down, false},
		{"one server and a comma", down + ",", false},
	} {
		nc, err := Connect(c.list, nats.DontRandomize(), nats.Timeout(5*time.Second), nats.MaxReconnects(0))
		if err == nil {
			nc.Close()
			t.Fatalf("%s: connected", c.name)
		}
		if Refused(err) != c.refused || errors.Is(err, nats.ErrAuthorization) != c.refused || Unreachable(err) == c.refused {
			t.Errorf("%s: %v, want a refusal: %v", c.name, err, c.refused)
		}
	}
}

// A server that lets the caller in wins over one that refuses, wherever it is in the list: init's sign-in without
// credentials must not take a refusal for the answer when another server lets anyone in. Then the first refusal counts.
func TestBestAnswer(t *testing.T) {
	refused, silent := nats.ErrAuthorization, nats.ErrNoServers
	for _, c := range []struct {
		name string
		errs []error
		want int
	}{
		{"refused, connected", []error{refused, nil}, 1},
		{"connected, refused", []error{nil, refused}, 0},
		{"silent, refused, connected", []error{silent, refused, nil}, 2},
		{"silent, refused, refused", []error{silent, refused, refused}, 1},
		{"silent, silent", []error{silent, silent}, -1},
	} {
		if got := bestAnswer(c.errs); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}
