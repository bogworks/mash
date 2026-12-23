package natsauth

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/nats-io/nats.go"
)

func TestSilentServer(t *testing.T) {
	err := SilentServer(fmt.Errorf("x: %w", nats.ErrNoServers), "tls://h:1")
	var se *ServerSilentError
	if !errors.As(err, &se) || err.Error() != "the server at tls://h:1 did not answer" || !errors.Is(err, nats.ErrNoServers) {
		t.Fatalf("%v", err)
	}
	if SilentServer(errors.New("x509: certificate signed by unknown authority"), "u") != nil || SilentServer(nats.ErrAuthorization, "u") != nil {
		t.Fatal("a refusal or a certificate problem is not silence")
	}
}

// A listener that accepted and closed at once gives the end of file: that is silence, not a refusal.
func TestUnreachableEndOfFile(t *testing.T) {
	for name, err := range map[string]error{
		"eof":         io.EOF,
		"wrapped eof": fmt.Errorf("read: %w", io.EOF),
		"unexpected":  io.ErrUnexpectedEOF,
		"i/o timeout": errors.New("read tcp 127.0.0.1:1: i/o timeout"),
		"no network":  &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)},
		"no route":    &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)},
	} {
		if !Unreachable(err) {
			t.Errorf("%s: not silent", name)
		}
		if se := SilentServer(err, "u"); se == nil {
			t.Errorf("%s: no ServerSilentError", name)
		}
	}
	if Unreachable(nats.ErrAuthorization) || Unreachable(nil) {
		t.Error("a refusal is not silence")
	}
}

func TestServerSilentErrorWithSeveralServers(t *testing.T) {
	e := &ServerSilentError{URL: "tls://a:1,tls://b:2"}
	if e.Error() != "no server in tls://a:1,tls://b:2 answered" {
		t.Fatal(e.Error())
	}
}

func TestRefusedServer(t *testing.T) {
	for _, err := range []error{nats.ErrAuthorization, fmt.Errorf("x: %w", nats.ErrAuthorization), errors.New("nats: Authorization Violation")} {
		var re *ServerRefusedError
		got := RefusedServer(err)
		if !errors.As(got, &re) || got.Error() != "the server refused the admin credentials" {
			t.Errorf("%v: %v", err, got)
		}
	}
	if RefusedServer(nats.ErrNoServers) != nil || RefusedServer(nil) != nil {
		t.Error("silence is not a refusal")
	}
}
