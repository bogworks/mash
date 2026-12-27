package endpoint

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

type confirmCounter struct{ n int }

func (c *confirmCounter) DoubleAck(context.Context) error { c.n++; return nil }

// With NoRecords, Refuse and Drop only log: with a state directory too, nothing is written in it.
func TestRefuseAndDropWithNoRecords(t *testing.T) {
	f := newFixture(t, "a")
	for _, state := range []string{"", t.TempDir()} {
		var logged strings.Builder
		cfg := f.cfg("a")
		cfg.StateDir = state
		e, err := OpenClientWith(context.Background(), cfg, ClientOptions{NoRecords: true, Log: log.New(&logged, "", 0)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(e.Close)
		if err := e.Refuse(7, "o.g.b", "not verified"); err != nil {
			t.Fatal(err)
		}
		if err := e.Drop(8, "o.g.b\nforged", "duplicate"); err != nil {
			t.Fatal(err)
		}
		want := "refused message 7 from o.g.b: not verified\ndropped message 8 from o.g.b\\x0aforged: duplicate\n"
		if logged.String() != want {
			t.Errorf("log %q, want %q", logged.String(), want)
		}
		if state != "" {
			if ents, err := os.ReadDir(state); err != nil || len(ents) != 0 {
				t.Errorf("state directory: %v, %v", ents, err)
			}
		}
	}
}

// Without NoRecords both are recorded, and a missing state directory is an error that the log line carries.
func TestRefuseAndDropRecorded(t *testing.T) {
	f := newFixture(t, "a")
	var logged strings.Builder
	cfg := f.cfg("a")
	cfg.StateDir = t.TempDir()
	e, err := OpenClientWith(context.Background(), cfg, ClientOptions{Log: log.New(&logged, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	if err := e.Refuse(7, "o.g.b", "not verified"); err != nil {
		t.Fatal(err)
	}
	if err := e.Drop(8, "", "duplicate"); err != nil {
		t.Fatal(err)
	}
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for file, seq := range map[string]uint64{refusedSeqsFile: 7, droppedSeqsFile: 8} {
		if _, seqs := readRefusedSeqs(filepath.Join(dir, file)); len(seqs) != 1 || seqs[0] != seq {
			t.Errorf("%s holds %v, want %d", file, seqs, seq)
		}
	}
	want := "refused message 7 from o.g.b: not verified\ndropped message 8 from (unknown sender): duplicate\n"
	if logged.String() != want {
		t.Errorf("log %q, want %q", logged.String(), want)
	}

	logged.Reset()
	e.cfg.StateDir = ""
	for _, err := range []error{e.Refuse(9, "o.g.b", "x"), e.Drop(10, "o.g.b", "y")} {
		if err == nil || err.Error() != "no state directory" {
			t.Errorf("without a state directory: %v", err)
		}
	}
	want = "refused message 9 from o.g.b: x; the refusal could not be recorded: no state directory\n" +
		"dropped message 10 from o.g.b: y; the drop could not be recorded: no state directory\n"
	if logged.String() != want {
		t.Errorf("log %q, want %q", logged.String(), want)
	}
}

// Confirm acknowledges only while the name is held: not before TakeName, and not after the lease is lost.
func TestConfirmNeedsTheName(t *testing.T) {
	f := newFixture(t, "a")
	e := f.client(t, "a")
	m := &confirmCounter{}
	if err := e.Confirm(context.Background(), m); err == nil || m.n != 0 {
		t.Fatalf("before TakeName: %v, acks %d", err, m.n)
	}
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.Confirm(context.Background(), m); err != nil || m.n != 1 {
		t.Fatalf("with the name: %v, acks %d", err, m.n)
	}
	e.loseOwn(&LeaseLostError{Key: e.key})
	if err := e.Confirm(context.Background(), m); err == nil || m.n != 1 {
		t.Fatalf("after the lease is lost: %v, acks %d", err, m.n)
	}
}

// Another session holds the lease and the watch has not noticed: with no kept verdict, Confirm reads the lease itself,
// returns an error and does not acknowledge.
func TestConfirmRefusesATakeoverTheWatchHasNotNoticed(t *testing.T) {
	bigRefresh(t)
	setVar(t, &LeaseWatchEvery, time.Hour)
	f := newFixture(t, "a")
	e := f.client(t, "a")
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	m := &confirmCounter{}
	if err := e.Confirm(context.Background(), m); err != nil || m.n != 1 {
		t.Fatalf("with the name: %v, acks %d", err, m.n)
	}
	putLease(t, f, tkey("a"), leaseValue{Instance: "third", Host: "elsewhere", PID: "1", Since: "x"})
	setLiveGet(e, nil) // drops the kept verdict; the read stays the real one
	if e.leaseGone.Load() {
		t.Fatal("the watch must not have noticed (it polls hourly)")
	}
	if err := e.Confirm(context.Background(), m); err == nil || m.n != 1 {
		t.Fatalf("after the takeover: %v, acks %d", err, m.n)
	}
}

// Right after Close a verdict confirmed just before is still kept: Confirm refuses all the same.
func TestConfirmRefusesAfterClose(t *testing.T) {
	setVar(t, &leaseConfirmFor, time.Hour)
	f := newFixture(t, "a")
	e := f.client(t, "a")
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	m := &confirmCounter{}
	if err := e.Confirm(context.Background(), m); err != nil || m.n != 1 {
		t.Fatalf("with the name: %v, acks %d", err, m.n)
	}
	e.Close()
	if err := e.Confirm(context.Background(), m); err == nil || m.n != 1 {
		t.Fatalf("after Close: %v, acks %d", err, m.n)
	}
}

// A name given up and taken again, as after a TakeName that failed once it had the lease, confirms again.
func TestConfirmAfterTheNameIsTakenAgain(t *testing.T) {
	f := newFixture(t, "a")
	e := f.client(t, "a")
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.stopLease()
	e.leaseKV = nil
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	m := &confirmCounter{}
	if err := e.Confirm(context.Background(), m); err != nil || m.n != 1 {
		t.Fatalf("with the name again: %v, acks %d", err, m.n)
	}
}

// blockedAck is a Delivered whose DoubleAck ignores its context and returns only when release is closed.
type blockedAck struct{ entered, release chan struct{} }

func newBlockedAck() blockedAck { return blockedAck{make(chan struct{}), make(chan struct{})} }

func (b blockedAck) DoubleAck(context.Context) error {
	close(b.entered)
	<-b.release
	return nil
}

// confirmBlocked takes the name and starts a Confirm with ctx that blocks after its check.
func confirmBlocked(t *testing.T, ctx context.Context) *Endpoint {
	t.Helper()
	f := newFixture(t, "a")
	e := f.client(t, "a")
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	m := newBlockedAck()
	confirmed := make(chan error, 1)
	go func() { confirmed <- e.Confirm(ctx, m) }()
	t.Cleanup(func() {
		close(m.release)
		if err := <-confirmed; err != nil {
			t.Errorf("Confirm: %v", err)
		}
	})
	<-m.entered
	return e
}

// closing calls Close and returns a channel that is closed when it returns.
func closing(e *Endpoint) <-chan struct{} {
	closed := make(chan struct{})
	go func() {
		e.Close()
		close(closed)
	}()
	return closed
}

func awaitClose(t *testing.T, closed <-chan struct{}) {
	t.Helper()
	select {
	case <-closed:
	case <-time.After(20 * time.Second):
		t.Fatal("Close did not return")
	}
}

// Close releases the lease only after the Confirms that passed their check have finished; one that starts meanwhile
// errors.
func TestCloseWaitsForAConfirm(t *testing.T) {
	setVar(t, &ackTimeout, time.Minute)
	f := newFixture(t, "a")
	e := f.client(t, "a")
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	kv := putLeaseKV(t, f)
	ms := []blockedAck{newBlockedAck(), newBlockedAck()}
	confirmed := make(chan error, len(ms))
	for _, m := range ms {
		go func() { confirmed <- e.Confirm(context.Background(), m) }()
		<-m.entered
	}
	closed := closing(e)
	for _, m := range ms {
		select {
		case <-closed:
			t.Fatal("Close returned while a Confirm was in progress")
		case <-time.After(300 * time.Millisecond):
		}
		if _, err := kv.Get(context.Background(), tkey("a")); err != nil {
			t.Fatalf("the lease while a Confirm is in progress: %v", err)
		}
		late := &confirmCounter{}
		if err := e.Confirm(context.Background(), late); err == nil || late.n != 0 {
			t.Fatalf("a Confirm after the lease was given up: %v, acks %d", err, late.n)
		}
		close(m.release)
		if err := <-confirmed; err != nil {
			t.Fatal(err)
		}
	}
	awaitClose(t, closed)
	if _, err := kv.Get(context.Background(), tkey("a")); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Fatalf("the lease after Close: %v", err)
	}
}

// A DoubleAck that ignores its context holds Close up for ackTimeout and no longer. ackTimeout is long enough here that
// a Close that waited a shorter time of its own would be seen. The upper bound leaves 5 s for a loaded host.
func TestCloseDoesNotWaitForAStuckConfirm(t *testing.T) {
	setVar(t, &ackTimeout, 3*time.Second)
	e := confirmBlocked(t, context.Background())
	start := time.Now()
	awaitClose(t, closing(e))
	if d := time.Since(start); d < ackTimeout {
		t.Fatalf("Close took %v, want at least %v", d, ackTimeout)
	} else if d > ackTimeout+5*time.Second {
		t.Fatalf("Close took %v, want at most %v", d, ackTimeout+5*time.Second)
	}
}

// A Confirm whose read of the lease outlasts Close's wait does not acknowledge, though the read then finds the name held.
func TestConfirmRefusesWhenCloseGivesTheNameUpDuringTheLeaseRead(t *testing.T) {
	setVar(t, &ackTimeout, 200*time.Millisecond)
	setVar(t, &leaseConfirmTimeout, time.Minute)
	f := newFixture(t, "a")
	e := f.client(t, "a")
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	held, err := e.leaseKV.Get(context.Background(), tkey("a"))
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	setLiveGet(e, func(context.Context, string) (jetstream.KeyValueEntry, error) {
		once.Do(func() { close(entered) })
		<-release
		return held, nil
	})
	m := &confirmCounter{}
	confirmed := make(chan error, 1)
	go func() { confirmed <- e.Confirm(context.Background(), m) }()
	<-entered
	awaitClose(t, closing(e))
	close(release)
	if err := <-confirmed; err == nil || m.n != 0 {
		t.Fatalf("a read that ended after Close: %v, acks %d", err, m.n)
	}
}

// Close waits for a Confirm until its context ends, and then no longer: ackTimeout is past awaitClose's limit here.
func TestCloseStopsWaitingWhenTheConfirmContextEnds(t *testing.T) {
	setVar(t, &ackTimeout, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	closed := closing(confirmBlocked(t, ctx))
	select {
	case <-closed:
		t.Fatal("Close returned before the Confirm's context ended")
	case <-time.After(3 * time.Second):
	}
	start := time.Now()
	cancel()
	awaitClose(t, closed)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Close took %v after the Confirm's context ended, want at most 5s", d)
	}
}
