package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
)

// An outage of a server list with users is still retried, and a refused sign-in still known, once the text is hidden.
func TestHiddenReasonStaysClassified(t *testing.T) {
	const u = "tls://a:FAKEPW1@127.0.0.1:1,tls://b:FAKEPW2@127.0.0.1:2"
	_, err := nats.Connect(u, nats.Secure(), nats.Timeout(time.Second))
	if err == nil {
		t.Fatal("connected")
	}
	down := fmt.Errorf("mash: connect: %w", config.RedactErr(err, u))
	refused := fmt.Errorf("mash: connect: %w", config.RedactErr(nats.ErrAuthorization, u))
	if !transient(down) || endpoint.IsAuthFailure(down) {
		t.Errorf("outage: transient=%v: %v", transient(down), down)
	}
	if transient(refused) || !endpoint.IsAuthFailure(refused) {
		t.Errorf("refused sign-in: transient=%v: %v", transient(refused), refused)
	}
	for _, e := range []error{down, refused} {
		if s := fmt.Sprintf("%v %+v %s", e, e, e); strings.Contains(s, "FAKE") {
			t.Errorf("leaks: %s", s)
		}
	}
}
