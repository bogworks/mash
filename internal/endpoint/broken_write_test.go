package endpoint

import (
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
			if got, damaged := listIn(t, e, c.name); !slices.Equal(got, []uint64{7, 12, 13}) || !damaged {
				t.Errorf("listed %v (damaged %v), want [7 12 13], damaged", got, damaged)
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

// seqFile is a new sequence list with the number 7 in it.
func seqFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), refusedSeqsFile)
	if err := os.WriteFile(p, []byte(refusedSeqsHeader+"s\n7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// wantList wants p to hold the numbers want, in any order, and damage as given.
func wantList(t *testing.T, p string, want []uint64, damaged bool) {
	t.Helper()
	l := readSeqList(p)
	var got []uint64
	for _, en := range l.Entries {
		got = append(got, en.Seq)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) || l.Damaged != damaged {
		b, _ := os.ReadFile(p)
		t.Errorf("listed %v (damaged %v), want %v (damaged %v); the file: %q", got, l.Damaged, want, damaged, b)
	}
}

// Two writers, as two serves at a handover: the write of the first breaks off while the second is under way.
func TestABrokenWriteBesideAnotherWriter(t *testing.T) {
	setVar(t, &seqLockWait, time.Minute)
	p := seqFile(t)
	half, second := make(chan struct{}), make(chan error, 1)
	var after error
	write := writeSeqLine
	setVar(t, &writeSeqLine, func(f *os.File, b []byte) (int, error) {
		if string(b) != "1200\n" {
			return write(f, b)
		}
		n, _ := write(f, b[:2])
		close(half)
		select { // the second cannot end while the first has the lock: this gives it the time to be waiting
		case after = <-second:
			second <- after
		case <-time.After(300 * time.Millisecond):
		}
		return n, errors.New("disk full")
	})
	go func() {
		<-half
		second <- appendSeqLine(p, "1300\n")
	}()
	if err := appendSeqLine(p, "1200\n"); err == nil {
		t.Fatal("the broken write did not fail the call")
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	wantList(t, p, []uint64{7, 1300}, true)
}

func TestManyWritersSomeOfWhoseWritesBreakOff(t *testing.T) {
	setVar(t, &seqLockWait, time.Minute)
	p := seqFile(t)
	write := writeSeqLine
	setVar(t, &writeSeqLine, func(f *os.File, b []byte) (int, error) {
		// The line may end a torn one first.
		num := strings.TrimPrefix(string(b), brokenMark+"\n")
		if seq, _ := strconv.Atoi(strings.TrimSpace(num)); seq%3 == 0 {
			n, _ := write(f, b[:len(b)-3]) // inside the number
			time.Sleep(time.Millisecond)
			return n, errors.New("disk full")
		}
		return write(f, b)
	})
	want := []uint64{7}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for seq := uint64(1000); seq < 1100; seq++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if appendSeqLine(p, strconv.FormatUint(seq, 10)+"\n") == nil {
				mu.Lock()
				defer mu.Unlock()
				want = append(want, seq)
			}
		}()
	}
	wg.Wait()
	if len(want) != 1+67 {
		t.Errorf("%d writes did not fail, want 67", len(want)-1)
	}
	wantList(t, p, want, true)
}

// hold takes the lock of the list p, as another serve has it while it writes; what it returns gives it back.
func hold(t *testing.T, p string) (release func()) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return func() { f.Close() }
}

// Another serve has the lock too long, with half a number written: nothing is added to it, and the call fails.
func TestAWriteWhileAnotherHasTheLockFails(t *testing.T) {
	setVar(t, &seqLockWait, 50*time.Millisecond)
	p := seqFile(t)
	release := hold(t, p)
	add := func(s string) {
		t.Helper()
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, werr := f.WriteString(s)
		if err := errors.Join(werr, f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	add("12")
	if err := appendSeqLine(p, "1300\n"); err == nil {
		t.Error("the append did not fail while another had the lock")
	}
	if b, err := os.ReadFile(p); err != nil || !strings.HasSuffix(string(b), "\n7\n12") {
		t.Errorf("the file: %q, %v; want nothing added", b, err)
	}
	add("00\n")
	release()
	if err := appendSeqLine(p, "1300\n"); err != nil {
		t.Fatal(err)
	}
	wantList(t, p, []uint64{7, 1200, 1300}, false)
}

func TestNoRecordWhileAnotherHasTheLock(t *testing.T) {
	setVar(t, &seqLockWait, 50*time.Millisecond)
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
			release := hold(t, filepath.Join(dir, c.name))
			if err := c.record(e, 12); err == nil {
				t.Error("recorded while another had the lock")
			}
			release()
			if err := c.record(e, 12); err != nil {
				t.Fatal(err)
			}
			if got, damaged := listIn(t, e, c.name); !slices.Equal(got, []uint64{7, 12}) || damaged {
				t.Errorf("listed %v (damaged %v), want [7 12]", got, damaged)
			}
		})
	}
}

// Another serve writes the list anew during the wait for the lock: the number does not go into the old file unseen.
func TestAWriteToAListThatWasReplacedFails(t *testing.T) {
	p := seqFile(t)
	setVar(t, &flockSeqList, func(int, int) error { return replaceFile(p, []byte(refusedSeqsHeader+"s\n7\n8\n")) })
	if err := appendSeqLine(p, "1200\n"); err == nil {
		t.Error("the append to the old file did not fail")
	}
	flockSeqList = syscall.Flock
	if err := appendSeqLine(p, "1200\n"); err != nil {
		t.Fatal(err)
	}
	wantList(t, p, []uint64{7, 8, 1200}, false)
}

// Without locks the append goes on, and a torn piece is ended by the next one.
func TestAppendOnAFileSystemWithoutLocks(t *testing.T) {
	setVar(t, &flockSeqList, func(int, int) error { return syscall.ENOTSUP })
	p := seqFile(t)
	breakWrite(t, refusedSeqsFile)
	if err := appendSeqLine(p, "1200\n"); err == nil {
		t.Fatal("the broken write did not fail the call")
	}
	if err := appendSeqLine(p, "1300\n"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(p); err != nil || !strings.HasSuffix(string(b), "\n7\n1"+brokenMark+"\n1300\n") {
		t.Errorf("the file: %q, %v; want the torn piece ended", b, err)
	}
	wantList(t, p, []uint64{7, 1300}, true)
}
