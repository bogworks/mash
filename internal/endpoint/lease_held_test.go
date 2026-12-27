package endpoint

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Confirm may run beside DropName and TakeName (run with -race).
func TestConfirmBesideDropNameAndTakeName(t *testing.T) {
	setVar(t, &leaseConfirmFor, 0)
	f := newFixture(t, "a")
	e := f.client(t, "a")
	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	for range 3 {
		wg.Go(func() {
			m := &confirmCounter{}
			for ctx.Err() == nil {
				_ = e.Confirm(context.Background(), m)
			}
		})
	}
	for range 30 {
		if err := e.TakeName(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		e.DropName()
	}
}

// A Confirm whose context ended is not waited for. It acknowledges nothing when it goes on after DropName, nor when
// the name was taken again by then: it may be held at the read of the lease, or before it.
func TestConfirmThatOutlastsDropName(t *testing.T) {
	for _, tc := range []struct {
		name            string
		atRead, another bool
	}{
		{"at the read, name dropped", true, false},
		{"at the read, name taken again", true, true},
		{"before the read, name dropped", false, false},
		{"before the read, name taken again", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setVar(t, &leaseConfirmFor, 0)
			f := newFixture(t, "a")
			e := f.client(t, "a")
			if err := e.TakeName(context.Background()); err != nil {
				t.Fatal(err)
			}
			hit, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			if tc.atRead {
				kv := putLeaseKV(t, f)
				setLiveGet(e, func(_ context.Context, key string) (jetstream.KeyValueEntry, error) {
					once.Do(func() {
						close(hit)
						<-release
					})
					return kv.Get(context.Background(), key)
				})
			} else {
				e.live.mu.Lock()
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m := &confirmCounter{}
			confirmed := make(chan error, 1)
			go func() { confirmed <- e.Confirm(ctx, m) }()
			if tc.atRead {
				<-hit
			} else {
				until(t, "the Confirm", func() bool {
					e.confirmMu.Lock()
					defer e.confirmMu.Unlock()
					return len(e.confirms) == 1
				})
				time.Sleep(200 * time.Millisecond) // it reaches the lock of the read
			}
			cancel()
			e.DropName()
			if tc.another {
				if err := e.TakeName(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if tc.atRead {
				close(release)
			} else {
				e.live.mu.Unlock()
			}
			if err := <-confirmed; err == nil || m.n != 0 {
				t.Errorf("%v, acks %d", err, m.n)
			}
		})
	}
}
