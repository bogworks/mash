package endpoint

import (
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// breakWrite makes the next write to the list called name break off after its first byte.
func breakWrite(t *testing.T, name string) {
	t.Helper()
	write, broken := writeSeqLine, false
	setVar(t, &writeSeqLine, func(f *os.File, b []byte) (int, error) {
		if broken || filepath.Base(f.Name()) != name {
			return write(f, b)
		}
		broken = true
		n, _ := write(f, b[:1])
		return n, errors.New("disk full")
	})
}

// listIn reads the list called name of e, with what readSeqList says of damage.
func listIn(t *testing.T, e *Endpoint, name string) ([]uint64, bool) {
	t.Helper()
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	l := readSeqList(filepath.Join(dir, name))
	var seqs []uint64
	for _, en := range l.Entries {
		seqs = append(seqs, en.Seq)
	}
	return seqs, l.Damaged
}

var brokenLists = []struct {
	name   string
	record func(*Endpoint, uint64) error
}{
	{refusedSeqsFile, func(e *Endpoint, seq uint64) error { _, err := e.recordRefusal(seq); return err }},
	{malformedSeqsFile, func(e *Endpoint, seq uint64) error { _, err := e.recordMalformedNew(seq, "unreadable"); return err }},
	{droppedSeqsFile, (*Endpoint).recordDropped},
	{deliveredSeqsFile, (*Endpoint).recordDelivered},
}

func brokenEndpoint(t *testing.T) *Endpoint {
	t.Helper()
	f := newFixture(t, "a")
	cfg := f.cfgState("a", t.TempDir(), false)
	e := f.client(t, "a")
	e.cfg = cfg
	e.log = log.New(io.Discard, "", 0)
	return e
}

func TestAWriteThatBreaksOffLeavesNoHalfNumber(t *testing.T) {
	for _, c := range brokenLists {
		t.Run(c.name, func(t *testing.T) {
			e := brokenEndpoint(t)
			if err := c.record(e, 7); err != nil {
				t.Fatal(err)
			}
			breakWrite(t, c.name)
			if err := c.record(e, 12); err == nil {
				t.Fatal("the broken write did not fail the call")
			}
			for _, seq := range []uint64{12, 12, 13} {
				if err := c.record(e, seq); err != nil {
					t.Fatal(err)
				}
			}
			if got, damaged := listIn(t, e, c.name); !slices.Equal(got, []uint64{7, 12, 13}) || damaged {
				t.Errorf("listed %v (damaged %v), want [7 12 13]", got, damaged)
			}
		})
	}
}

// A half line that an older mash, or a kill, left: not a number, and not joined with the next one.
func TestAHalfLineLeftBehindIsNotANumber(t *testing.T) {
	for _, c := range brokenLists {
		t.Run(c.name, func(t *testing.T) {
			e := brokenEndpoint(t)
			if err := c.record(e, 7); err != nil {
				t.Fatal(err)
			}
			dir, err := SpoolDir(e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, c.name)
			f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			_, werr := f.WriteString("1")
			if err := errors.Join(werr, f.Close()); err != nil {
				t.Fatal(err)
			}
			if got, damaged := listIn(t, e, c.name); !slices.Equal(got, []uint64{7}) || !damaged {
				t.Errorf("before the next write: listed %v (damaged %v), want [7], damaged", got, damaged)
			}
			if err := c.record(e, 12); err != nil {
				t.Fatal(err)
			}
			if got, damaged := listIn(t, e, c.name); !slices.Equal(got, []uint64{7, 12}) || !damaged {
				t.Errorf("after it: listed %v (damaged %v), want [7 12], damaged", got, damaged)
			}
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("mode %v %v", fi.Mode(), err)
			}
		})
	}
}

// The write of 12 broke off and was tried again. Mail 112, which nobody judged, is shown when it comes a second time.
func TestMailWithTheJoinedNumberIsShown(t *testing.T) {
	g := newRig(t, 0)
	cfg := g.f.cfgState("a", g.state, false)
	ep, ev, stop := serveCfg(t, cfg)
	defer stop()
	for range 111 {
		g.send("filler")
	}
	waitAckFloor(t, ep, 111)
	breakWrite(t, refusedSeqsFile)
	if _, err := ep.recordRefusal(12); err == nil {
		t.Fatal("the broken write did not fail the call")
	}
	if _, err := ep.recordRefusal(12); err != nil {
		t.Fatal(err)
	}
	ev.fail.Store(1) // so that #112 is delivered a second time
	if seq := g.send("the hundred and twelfth"); seq != 112 {
		t.Fatalf("sent #%d, want #112", seq)
	}
	waitAckFloor(t, ep, 112)
	untilWithin(t, 5*time.Second, "#112 shown", func() bool {
		return strings.Contains(strings.Join(ev.all(), "\n"), "the hundred and twelfth")
	}, nil)
}
