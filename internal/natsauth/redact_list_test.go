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

// A list with users: the refusal names no server, because the one after the last "@" may not be the refused one.
func TestRefusalOfAListWithUsersNamesNoServer(t *testing.T) {
	for _, u := range []string{
		"nats://a.example:4222,tls://u:FAKEPW@b.example:4222",
		"http://a.example:4222,tls://u:FAKEPW@b.example:4222",
		"tls://bob:FAKE,SECRET,PW@b.example:4222",
	} {
		_, _, err := RequireTLS(u, false)
		if err == nil {
			t.Errorf("RequireTLS(%q): accepted", u)
			continue
		}
		for _, no := range []string{"a.example", "b.example", "FAKE", "SECRET", "PW@"} {
			if strings.Contains(err.Error(), no) {
				t.Errorf("RequireTLS(%q) names %q: %v", u, no, err)
			}
		}
	}
}
