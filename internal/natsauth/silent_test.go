package natsauth

import (
	"errors"
	"fmt"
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
