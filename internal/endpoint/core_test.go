package endpoint

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
