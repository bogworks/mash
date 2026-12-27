package endpoint

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

// A loss is told before its line is written, so a log that blocks does not keep it: by the watch and by the refresh.
func TestLossIsToldWithTheLogStuck(t *testing.T) {
	for _, tc := range []struct {
		name           string
		watch, refresh time.Duration
		line           string
	}{
		{"watch", 50 * time.Millisecond, time.Hour, "a newer session took"},
		{"refresh", time.Hour, 100 * time.Millisecond, "lease"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setVar(t, &LeaseWatchEvery, tc.watch)
			setVar(t, &LeaseRefresh, tc.refresh)
			f := newFixture(t, "a")
			e := f.client(t, "a")
			w := &stuckWriter{wrote: make(chan struct{}), letGo: make(chan struct{})}
			var once sync.Once
			release := func() { once.Do(func() { close(w.letGo) }) }
			t.Cleanup(release) // before Close
			e.log = log.New(w, "", 0)
			if err := e.TakeName(context.Background()); err != nil {
				t.Fatal(err)
			}
			kept := make(chan error, 1)
			go func() { kept <- e.KeepName(context.Background()) }()
			putLease(t, f, tkey("a"), leaseValue{Instance: "other", Host: "h", PID: "1", Since: "x"})
			select {
			case err := <-kept:
				var lost *LeaseLostError
				if !errors.As(err, &lost) {
					t.Errorf("KeepName: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the loss was not told")
			}
			select {
			case <-w.wrote:
				if !strings.Contains(w.first, tc.line) {
					t.Errorf("the line %q", w.first)
				}
			case <-time.After(10 * time.Second):
				t.Error("no line was written")
			}
		})
	}
}

// KeepName tells a loss at once, also while its directory poller is stuck in a log line.
func TestKeepNameTellsALossWithThePollerStuck(t *testing.T) {
	setVar(t, &DirectoryPoll, 20*time.Millisecond)
	f := newFixture(t, "a", "b")
	e := f.client(t, "a")
	w := &stuckWriter{wrote: make(chan struct{}), letGo: make(chan struct{})}
	t.Cleanup(func() { close(w.letGo) }) // before Close
	e.log = log.New(w, "", 0)
	setFetchHook(t, func(key string) error {
		if key == tkey("b") {
			return errors.New("no read") // the poller logs the partial load
		}
		return nil
	})
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	kept := make(chan error, 1)
	go func() { kept <- e.KeepName(context.Background()) }()
	select {
	case <-w.wrote:
	case <-time.After(10 * time.Second):
		t.Fatal("the poller wrote no line")
	}
	go e.loseOwn(&LeaseLostError{Key: e.key})
	select {
	case err := <-kept:
		var lost *LeaseLostError
		if !errors.As(err, &lost) {
			t.Errorf("KeepName: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("KeepName did not return within a second of the loss")
	}
}
