package mash

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// heldLog is a log that is held up: the one who reports a message with at in it waits until release.
type heldLog struct {
	at           string
	hit, open    chan struct{}
	once, opened sync.Once
}

func newHeldLog(at string) *heldLog {
	return &heldLog{at: at, hit: make(chan struct{}), open: make(chan struct{})}
}

func (l *heldLog) release()                                 { l.opened.Do(func() { close(l.open) }) }
func (l *heldLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *heldLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *heldLog) WithGroup(string) slog.Handler            { return l }

func (l *heldLog) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, l.at) {
		l.once.Do(func() { close(l.hit) })
		<-l.open
	}
	return nil
}

func (l *heldLog) wait(t *testing.T) {
	t.Helper()
	select {
	case <-l.hit:
	case <-time.After(30 * time.Second):
		t.Fatalf("nothing with %q was reported", l.at)
	}
}

// takeOver writes another holder into the entry of alice's name.
func (d *deployment) takeOver(t *testing.T) {
	t.Helper()
	js, err := jetstream.New(d.env.Conn(t, d.env.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.LeaseBucket)
	if err != nil {
		t.Fatal(err)
	}
	val := []byte(`{"instance_id":"other","host":"h","pid":"1","since":"x"}`)
	if _, err := kv.Put(context.Background(), address(t, alice).Flat(), val); err != nil {
		t.Fatal(err)
	}
}

// The name is lost while the directory loads, after it was taken: Hold holds nothing, and no service starts.
func TestHoldNameLostWhileItStarts(t *testing.T) {
	for _, removed := range []bool{false, true} {
		name, want := "taken over", ErrNameHeld
		if removed {
			name, want = "removed", ErrCredentials
		}
		t.Run(name, func(t *testing.T) {
			shortWatch(t)
			d := start(t, testenv.Options{})
			a, _ := d.add(t, alice)
			// A record that cannot be used is reported while the directory loads: the load is held there.
			held := newHeldLog("skipping directory record")
			a.Log = slog.New(held)
			e := openOK(t, a)
			t.Cleanup(held.release) // before Close
			if _, err := d.directory(t).Put(context.Background(), address(t, bob).Flat(), []byte("junk")); err != nil {
				t.Fatal(err)
			}
			beats, err := d.env.Conn(t, d.env.AdminCreds).SubscribeSync("agents.hb.>")
			if err != nil {
				t.Fatal(err)
			}
			before := e.ep.Instance() // a registered service gives its own
			out := make(chan error, 1)
			go func() { out <- e.Hold(within(t, 30*time.Second)) }()
			held.wait(t)
			if removed {
				if err := d.adm["alice"].Deprovision(context.Background(), address(t, alice)); err != nil {
					t.Fatal(err)
				}
			} else {
				d.takeOver(t)
			}
			eventually(t, "lost", e.ep.NameLost)
			held.release()
			wantKind(t, <-out, want)
			wantKind(t, e.holding(), ErrNotHeld)
			if got := e.ep.Instance(); got != before {
				t.Errorf("a service was registered: instance %q", got)
			}
			if m, err := beats.NextMsg(time.Second); err == nil {
				t.Errorf("a heartbeat was sent: %s", m.Data)
			}
		})
	}
}

// A log that is held up does not keep a takeover from being acted on, whether the watch or the refresh sees it.
func TestHoldNameTakenWithTheLogHeldUp(t *testing.T) {
	for _, path := range []string{"watch", "refresh"} {
		t.Run(path, func(t *testing.T) {
			// Only the one path can see it: the other comes an hour later.
			watch, refresh := endpoint.LeaseWatchEvery, endpoint.LeaseRefresh
			t.Cleanup(func() { endpoint.LeaseWatchEvery, endpoint.LeaseRefresh = watch, refresh }) // after Close
			if path == "watch" {
				endpoint.LeaseWatchEvery, endpoint.LeaseRefresh = 100*time.Millisecond, time.Hour
			} else {
				endpoint.LeaseWatchEvery, endpoint.LeaseRefresh = time.Hour, 200*time.Millisecond
			}
			d, a, _, other := holdPair(t)
			held := newHeldLog("")
			a.Log = slog.New(held)
			e := openOK(t, a)
			t.Cleanup(held.release) // before Close
			holdOK(t, e)
			d.takeOver(t)
			eventually(t, "lost", func() bool { return e.holding() != nil })
			wantKind(t, e.holding(), ErrNameHeld)
			eventually(t, "the service gone", func() bool {
				_, err := other.Ask(within(t, 2*time.Second), alice, "there?")
				return errors.Is(err, ErrNotOnline)
			})
			held.wait(t) // the line is still written
		})
	}
}

// A log that is held up while the directory loads keeps neither Hold, nor the name, nor Close.
func TestHoldWithTheLogHeldWhileTheDirectoryLoads(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	free := a // the same name, with no log
	held := newHeldLog("skipping directory record")
	a.Log = slog.New(held)
	e := openOK(t, a)
	t.Cleanup(held.release) // before Close
	if _, err := d.directory(t).Put(context.Background(), address(t, bob).Flat(), []byte("junk")); err != nil {
		t.Fatal(err)
	}
	if err := e.Hold(within(t, 2*time.Second)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Hold: %v", err)
	}
	held.wait(t) // it was the log that Hold gave up on
	other := openOK(t, free)
	eventually(t, "the name free", func() bool { return other.Hold(within(t, 5*time.Second)) == nil })
	closed := make(chan struct{})
	go func() { _ = e.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(20 * time.Second):
		t.Fatal("Close did not return")
	}
}
