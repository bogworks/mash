package echo_test

import (
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/echo"
)

// All fake.
func TestOK(t *testing.T) {
	for w, want := range map[string]bool{
		"bob": true, "alice.dev.design": true, "": true, "--bogus": true, "keyJar": true,
		strings.Repeat("x", 40): true, strings.Repeat("x", 41): false,
		"eyJfake": false, " eyJfake": false, "--eyJfake": false, "x=eyJfake": false, "tls://eyJfake:4222": false,
		"SUAFAKESEEDAAAAAAAAAAAAAAAA": false, "-SUAFAKESEEDAAAAAAAAAAAAAAAA": false,
		"a,SUAFAKESEEDAAAAAAAAAAAAAAAA": false,
		"user:FAKE@host":                false, "nats://FAKE@host": false,
	} {
		if got := echo.OK(w); got != want {
			t.Errorf("OK(%q) = %v, want %v", w, got, want)
		}
	}
}

func TestQuote(t *testing.T) {
	if got := echo.Quote("a\x1b"); got != `"a\x1b"` {
		t.Errorf("Quote = %s", got)
	}
	if got := echo.Quote("eyJfake"); got != echo.Hidden {
		t.Errorf("Quote = %s", got)
	}
}

func TestPath(t *testing.T) {
	long := "/home/alice@corp.example/" + strings.Repeat("d/", 40) + "bob.creds"
	for _, w := range []string{"bob.creds", long, "nats.example.net", "-"} {
		if got := echo.Path(w); got != w {
			t.Errorf("Path(%q) = %q", w, got)
		}
	}
	for _, w := range []string{"eyJfake", "/tmp/eyJfake", "nats://SUAFAKESEEDAAAAAAAAAAAAAAAA", "user:FAKE@host", "tls://FAKE@host"} {
		if got := echo.Path(w); got != echo.Hidden {
			t.Errorf("Path(%q) = %q", w, got)
		}
	}
}
