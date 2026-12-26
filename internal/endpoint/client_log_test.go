package endpoint

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The core prints nothing by itself: with no ClientOptions.Log nothing reaches standard error, and what the NATS client
// reports goes to PlainLog.
func TestClientPrintsOnlyThroughItsLoggers(t *testing.T) {
	f := newFixture(t, "a")
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = file
	t.Cleanup(func() {
		os.Stderr = was
		_ = file.Close()
	})
	silent := f.leanClient(t, "a", ClientOptions{})
	if silent.log.Writer() != io.Discard || silent.plainLog.Writer() != io.Discard {
		t.Error("an endpoint with no Log does not discard")
	}
	reports := make(lineChan, 8)
	ep := f.leanClient(t, "a", ClientOptions{PlainLog: log.New(reports, "mash: ", 0)})
	// Refused by the permissions, which only the connection's error handler hears of.
	seen := silent.refusals.seen.Load()
	for _, e := range []*Endpoint{silent, ep} {
		if err := e.nc.Publish("agents.mail.another.x.y", nil); err != nil {
			t.Fatal(err)
		}
		if err := e.nc.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case line := <-reports:
		if !strings.HasPrefix(line, "mash: nats: ") {
			t.Errorf("PlainLog got %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("PlainLog got nothing")
	}
	// Flush does not wait for the handler. It counts an error after it has logged it, so once silent's count moves,
	// whatever it would print is printed.
	for deadline := time.Now().Add(10 * time.Second); silent.refusals.seen.Load() == seen; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the silent connection's error handler heard nothing")
		}
	}
	raw, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 0 {
		t.Errorf("standard error: %q", raw)
	}
}

type lineChan chan string

func (c lineChan) Write(p []byte) (int, error) {
	select {
	case c <- string(p):
	default:
	}
	return len(p), nil
}
