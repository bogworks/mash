package natsauth

import (
	"errors"
	"strings"
	"testing"
)

// The passwords are fake: a comma or "://" in one must not put a part of it in the refusal.
func TestRedactedRefusalWithCommaOrSchemeInPassword(t *testing.T) {
	for _, u := range []string{
		"nats://FAKE,PW@b.example:4222",
		"tls://bob:a,FAKE,PW@b.example:4222",
		"bob:FAKE://PW@b.example:4222",
		"tls://bob:a,FAKE://PW@b.example:4222",
	} {
		_, _, err := RequireTLS(u, false)
		if err == nil || strings.Contains(err.Error(), "FAKE") || strings.Contains(err.Error(), "fake") || strings.Contains(err.Error(), "PW") {
			t.Errorf("RequireTLS(%q): %v", u, err)
		}
	}
	var plain *PlainRefusalError
	if _, _, err := RequireTLS("nats://FAKE,PW@b.example:4222", false); !errors.As(err, &plain) {
		t.Errorf("still a plain refusal: %v", err)
	}
}
