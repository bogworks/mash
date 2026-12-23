package endpoint

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/spool"
	"github.com/bogworks/mash/internal/store"
)

// runUntilStuck runs a new session of "a" up to its first delivery, then blocks its log, breaks something with fault,
// waits for the line that sticks, which has to hold want, and ends the run. Run has to return all the same.
func runUntilStuck(t *testing.T, sp *spool.Spool, stateDir string, fault func(*fixture, *Endpoint, *events), want string) (*fixture, *Endpoint) {
	t.Helper()
	f := newFixture(t, "a", "b")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := f.cfg("a")
	cfg.StateDir = stateDir
	ep, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if sp != nil {
		if err := ep.SetSpool(*sp, ""); err != nil {
			t.Fatal(err)
		}
	}
	w := &stuckWriter{wrote: make(chan struct{}), letGo: make(chan struct{})}
	ep.log = log.New(w, "", 0)
	ev := &events{}
	ran := make(chan error, 1)
	go func() { ran <- ep.Run(ctx, ev.deliver) }()
	t.Cleanup(func() { close(w.letGo) })
	if _, err := f.client(t, "b").Send(ctx, tdot("a"), "up", 0); err != nil {
		t.Fatal(err)
	}
	ev.waitFor(t, 1, 30*time.Second)
	fault(f, ep, ev)
	select {
	case <-w.wrote:
	case <-time.After(30 * time.Second):
		t.Fatal("nothing was logged")
	}
	if !strings.Contains(w.first, want) {
		t.Fatalf("stuck in %q, want a line with %q", w.first, want)
	}
	cancel()
	select {
	case err := <-ran:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run still waits on the blocked log")
	}
	return f, ep
}

// leaseEntry reads key from the lease bucket on a connection of its own.
func leaseEntry(t *testing.T, f *fixture, key string) error {
	t.Helper()
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.LeaseBucket)
	if err != nil {
		t.Fatal(err)
	}
	_, err = kv.Get(context.Background(), key)
	return err
}

// closeReleases closes ep and checks that the lease it held is gone.
func closeReleases(t *testing.T, f *fixture, ep *Endpoint) {
	t.Helper()
	if err := leaseEntry(t, f, ep.key); err != nil {
		t.Fatalf("the lease before Close: %v", err)
	}
	ep.Close()
	if err := leaseEntry(t, f, ep.key); !errors.Is(err, jetstream.ErrKeyNotFound) && !errors.Is(err, jetstream.ErrKeyDeleted) {
		t.Fatalf("the lease after Close: %v, want it released", err)
	}
}

// Run returns though the directory poll is stuck in a log line, with the server away (#2914).
func TestRunReturnsWithTheDirectoryPollStuckInALogLine(t *testing.T) {
	oldPoll, oldRefresh := DirectoryPoll, LeaseRefresh
	DirectoryPoll, LeaseRefresh = 100*time.Millisecond, time.Hour // the poll is the one to log
	t.Cleanup(func() { DirectoryPoll, LeaseRefresh = oldPoll, oldRefresh })
	f, ep := runUntilStuck(t, nil, "", func(f *fixture, _ *Endpoint, _ *events) { f.e.Shutdown() }, "directory")
	f.e.Restart(t) // the server is back, so the release can be seen
	until(t, "reconnected", ep.nc.IsConnected)
	closeReleases(t, f, ep)
}

// The same for the two goroutines that write the session record, when the record cannot be written (#2914).
func TestRunReturnsWithTheSessionRecordStuckInALogLine(t *testing.T) {
	for _, c := range []struct {
		name            string
		traffic, record time.Duration
	}{
		{"sampled", 50 * time.Millisecond, time.Hour},
		{"recorded", time.Hour, 50 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			oldTraffic, oldRecord := trafficEvery, recordEvery
			trafficEvery, recordEvery = c.traffic, c.record
			t.Cleanup(func() { trafficEvery, recordEvery = oldTraffic, oldRecord })
			sp := spool.Spool{Dir: t.TempDir() + "/spool"}
			f, ep := runUntilStuck(t, &sp, "", func(*fixture, *Endpoint, *events) {
				// A folder where the record's file belongs: no write of the record succeeds.
				p := filepath.Join(sp.Dir, ".hookstate")
				until(t, "the record replaced by a folder", func() bool {
					_ = os.Remove(p)
					return os.Mkdir(p, 0o700) == nil
				})
			}, "session record:")
			// The line is still stuck: the spool lock is free for another serve or a hook.
			lctx, lcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer lcancel()
			unlock, err := sp.LockContext(lctx)
			if err != nil {
				t.Fatalf("the spool lock with the log line stuck: %v", err)
			}
			unlock()
			closeReleases(t, f, ep)
		})
	}
}

// The same for the delivery worker, which the stop of consume waits for (#2924).
func TestRunReturnsWithTheDeliveryWorkerStuckInALogLine(t *testing.T) {
	f, ep := runUntilStuck(t, nil, "", func(f *fixture, _ *Endpoint, ev *events) {
		ev.fail.Store(1)
		if _, err := f.client(t, "b").Send(context.Background(), tdot("a"), "again", 0); err != nil {
			t.Fatal(err)
		}
	}, "delivery failed")
	closeReleases(t, f, ep)
}

// The same for the relay counters: their writer is stuck in a log line, so the stop gives up on it and says so on the
// same terminal (#2924).
func TestRunReturnsWithTheRelayCountersStuckInALogLine(t *testing.T) {
	f, ep := runUntilStuck(t, nil, t.TempDir(), func(_ *fixture, ep *Endpoint, _ *events) {
		// A folder where the counters file belongs: no write of the counters succeeds.
		if err := os.MkdirAll(ep.relayCountersPath(), 0o700); err != nil {
			t.Fatal(err)
		}
		ep.relay.inbound(99, tdot("b"), true) // a change to write, with no log line of its own
	}, "relay counters not written")
	closeReleases(t, f, ep)
}
