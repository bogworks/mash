package endpoint

import (
	"context"
	"log"
	"sync"
	"testing"
	"time"
)

// stuckWriter is a terminal held up: a write does not return until it is let go.
type stuckWriter struct {
	once         sync.Once
	wrote, letGo chan struct{}
}

func (w *stuckWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.wrote) })
	<-w.letGo
	return len(p), nil
}

// Close returns though the lease refresh is stuck in a log line, and so the release's own line would be (#2468).
func TestCloseReturnsWithTheLeaseStuckInALogLine(t *testing.T) {
	old := LeaseRefresh
	LeaseRefresh = 100 * time.Millisecond
	t.Cleanup(func() { LeaseRefresh = old })
	f := newFixture(t, "a")
	ep, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	w := &stuckWriter{wrote: make(chan struct{}), letGo: make(chan struct{})}
	t.Cleanup(func() { close(w.letGo) })
	ep.log = log.New(w, "", 0)
	f.e.Shutdown() // the refresh now fails, and says so
	select {
	case <-w.wrote:
	case <-time.After(30 * time.Second):
		t.Fatal("the refresh logged nothing")
	}
	closed := make(chan struct{})
	go func() { ep.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(30 * time.Second):
		t.Fatal("Close still waits on the blocked log")
	}
}
