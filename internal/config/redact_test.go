package config

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/natsauth"
)

// Every password below is fake. Each holds "FAKE" or "PW", and neither may show up in anything printed.
var malformedSecrets = []string{
	"tls://FAKETOKEN/rest@b.invalid:4222",
	"tls://bob:99999/PW@b.invalid:4222",
	"tls://bob:4222/PW@b.invalid:4222",
	"tls://bob:FAKE,PW@b.invalid:4222",
	"tls://bob:FAKE,x,PW@b.invalid:4222",
	"bob:FAKE://PW@b.invalid:4222",
	"FAKE://PW@b.invalid:4222",
	"tls://bob:FAKE://PW@b.invalid:4222",
}

func leaks(s string) bool {
	return strings.Contains(s, "FAKE") || strings.Contains(s, "PW") || strings.Contains(s, "99999")
}

// The errors are the NATS client's own: it dials what it misreads, so the DNS and dial errors quote the password.
func TestRedactMalformedPassword(t *testing.T) {
	for _, u := range malformedSecrets {
		if got := RedactURL(u); leaks(got) {
			t.Errorf("RedactURL(%q) leaks: %s", u, got)
		}
		nc, err := nats.Connect(u, nats.Secure(), nats.Timeout(time.Second))
		if err == nil {
			nc.Close()
			t.Fatalf("connected to %q", u)
		}
		if got := RedactErr(err, u).Error(); leaks(got) {
			t.Errorf("RedactErr(%q) leaks: %s", u, got)
		}
	}
}

// A valid list with users is not called invalid.
func TestRedactErrServerListWithUsers(t *testing.T) {
	u := "tls://a:FAKEPW1@h1:4222,tls://b:FAKEPW2@h2:4222"
	if got := RedactErr(errors.New("dial h1: refused"), u).Error(); got != natsauth.HiddenReason {
		t.Errorf("%s", got)
	}
}
