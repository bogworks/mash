package endpoint

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/store"
	"github.com/nats-io/nats.go/jetstream"
)

// stuckWriter is a terminal held up: a write does not return until it is let go.
type stuckWriter struct {
	once         sync.Once
	wrote, letGo chan struct{}
	first        string // the line that stuck; read it after wrote
}

func (w *stuckWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		w.first = string(p)
		close(w.wrote)
	})
	<-w.letGo
	return len(p), nil
}

// Close returns though the lease refresh is stuck in a log line, and it still gives the lease back (#2468).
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
	ep.log.SetOutput(w)
	// A lease entry too large for the bucket makes the refresh fail, and say so, with the server up. The delete that
	// releases the lease is small enough to pass.
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	stream, err := js.Stream(context.Background(), "KV_"+store.LeaseBucket)
	if err != nil {
		t.Fatal(err)
	}
	was := stream.CachedInfo().Config
	small := was
	small.MaxMsgSize = 128
	if _, err := js.UpdateStream(context.Background(), small); err != nil {
		t.Fatal(err)
	}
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
	if _, err := js.UpdateStream(context.Background(), was); err != nil {
		t.Fatal(err)
	}
	again, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatalf("the lease was not given back: %v", err)
	}
	again.Close()
}
