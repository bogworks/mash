package endpoint

import (
	"bytes"
	"context"
	"log"
	"testing"

	"github.com/bogworks/mash/internal/sapsdk/discovery"
)

// Two endpoints of one process share nothing that one of them can set: the discovery checks, the loggers and the
// before-ack hook are each endpoint's own.
func TestTwoEndpointsShareNoSetting(t *testing.T) {
	if s5Switch.Load() != nil {
		t.Fatal("a test left s5Switch set")
	}
	f := newFixture(t, "a", "b")
	var logA, logB bytes.Buffer
	a, err := OpenClientWith(context.Background(), f.cfg("a"), ClientOptions{VerifyDiscovery: discovery.VerifyView,
		Log: log.New(&logA, "", 0), BeforeAck: func(uint64) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := OpenClientWith(context.Background(), f.cfg("b"), ClientOptions{Log: log.New(&logB, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if !a.VerifiesDiscovery() || b.VerifiesDiscovery() {
		t.Fatalf("verifies discovery: a %v, b %v; want true and false", a.VerifiesDiscovery(), b.VerifiesDiscovery())
	}
	if a.failBeforeAck == nil || b.failBeforeAck != nil {
		t.Fatal("the before-ack hook of one endpoint reached the other")
	}
	logA.Reset()
	logB.Reset()
	a.log.Print("from a")
	b.plainLog.Print("plain from b")
	b.log.Print("log from b")
	if got, want := logA.String(), "from a\n"; got != want {
		t.Errorf("a's logger got %q, want %q", got, want)
	}
	if got, want := logB.String(), "plain from b\nlog from b\n"; got != want {
		t.Errorf("b's logger got %q, want %q", got, want)
	}
}
