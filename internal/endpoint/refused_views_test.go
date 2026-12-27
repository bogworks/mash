package endpoint

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/storedmsg"
	"github.com/nats-io/nats.go/jetstream"
)

// A malformed entry, a not-verified entry and an entry on both lists: the third is one row, counted once, as malformed.
func TestRefusedClassesBothListsCountOnceAsMalformed(t *testing.T) {
	mal := []seqEntry{{Seq: 2, Class: sapsdk.ClassTimeNotUTC}, {Seq: 5, Class: sapsdk.ClassSpaceInSubject}}
	unv := []uint64{3, 5}
	out := map[uint64]string{}
	addRefused(out, mal, unv, 1, 10)
	rc := countRefused(out)
	if rc.Total != 3 || rc.ByClass[sapsdk.ClassTimeNotUTC] != 1 || rc.ByClass[sapsdk.ClassSpaceInSubject] != 1 || rc.ByClass[ClassNotVerified] != 1 {
		t.Fatalf("counts: %+v", rc)
	}
	if out[5] != sapsdk.ClassSpaceInSubject {
		t.Fatalf("seq 5 class %q, want malformed", out[5])
	}
}

// An entry the stream aged out is not counted; an entry with no class is an unreadable header.
func TestRefusedClassesAgingOutLowersCounts(t *testing.T) {
	mal := []seqEntry{{Seq: 2, Class: sapsdk.ClassTimeNotUTC}, {Seq: 8}}
	unv := []uint64{3, 9}
	count := func(first, last uint64) RefusedCounts {
		out := map[uint64]string{}
		addRefused(out, mal, unv, first, last)
		return countRefused(out)
	}
	if rc := count(1, 10); rc.Total != 4 || rc.ByClass[sapsdk.ClassUnreadable] != 1 {
		t.Fatalf("all: %+v", rc)
	}
	if rc := count(4, 10); rc.Total != 2 || rc.ByClass[ClassNotVerified] != 1 {
		t.Fatalf("aged: %+v", rc)
	}
	if rc := count(10, 10); rc.Total != 0 || len(rc.ByClass) != 0 {
		t.Fatalf("all gone: %+v", rc)
	}
}

// With no stream to ask, the lists on disk are counted; a list of another stream is not.
func TestRefusedCountsOnDisk(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{Owner: "acme", Group: "demo", Name: "bob", StateDir: dir}
	sp, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sp, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(sp, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(malformedSeqsFile, "stream s1\n2 "+sapsdk.ClassTimeNotUTC+"\n5 "+sapsdk.ClassSpaceInSubject+"\n")
	write(refusedSeqsFile, "stream s1\n3\n5\n")
	rc := RefusedCountsOnDisk(cfg)
	if rc.Total != 3 || rc.ByClass[ClassNotVerified] != 1 {
		t.Fatalf("counts: %+v", rc)
	}
	write(refusedSeqsFile, "stream other\n3\n5\n")
	if rc := RefusedCountsOnDisk(cfg); rc.Total != 2 {
		t.Fatalf("a list of another stream counted: %+v", rc)
	}
}

// Refused mail of the last 7 days is never counted lower than it is and shown as exact: a time that cannot be read
// counts as recent, and a search that cannot be finished gives no count.
func TestRecentRefusedNeverShowsASmallerNumber(t *testing.T) {
	now := time.Now()
	since := now.Add(-RecentRefused)
	old, recent := since.Add(-time.Hour), now.Add(-time.Hour)
	// 'o' stored before since, 'r' after it, 'h' hidden headers, 'g' gone.
	get := func(pattern string) storedTime {
		return func(_ context.Context, seq uint64) (time.Time, error) {
			switch pattern[seq-1] {
			case 'o':
				return old, nil
			case 'r':
				return recent, nil
			case 'h':
				return time.Time{}, storedmsg.ErrHidden
			}
			return time.Time{}, jetstream.ErrMsgNotFound
		}
	}
	classesOf := func(pattern string) map[uint64]string {
		m := map[uint64]string{}
		for i := range pattern {
			m[uint64(i+1)] = ClassNotVerified
		}
		return m
	}
	hidden40 := "hhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhh"
	for _, c := range []struct {
		pattern string
		want    int
		newest  bool
	}{
		{"oorr", 2, true},
		{"oooo", 0, false},
		{"oorhr", 3, true},
		{"oohrr", 3, true},
		{"hoorr", 2, true},
		{"oorrh", 3, true},
		{"oooh", 1, false},
		{"rr" + hidden40, 42, true},
		{"oo" + hidden40 + "rr", 42, true},
		{"oo" + hidden40, 40, false},
		{hidden40, 40, false},
		{"oorrg", 2, true},
		{"ggg", 0, false},
	} {
		got, newest := recentRefused(t.Context(), get(c.pattern), classesOf(c.pattern), since)
		if got.Total != c.want || !newest.IsZero() != c.newest {
			t.Errorf("%s: %d refused (newest known %v), want %d (%v)", c.pattern, got.Total, !newest.IsZero(), c.want, c.newest)
		}
	}

	// the time budget runs out after n reads: no count at all
	const pattern = "rrrrrrrrrrrrrrrr"
	for n := range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		reads := 0
		slow := func(ctx context.Context, seq uint64) (time.Time, error) {
			if reads == n {
				cancel()
				return time.Time{}, context.DeadlineExceeded
			}
			reads++
			return get(pattern)(ctx, seq)
		}
		if got, _ := recentRefused(ctx, slow, classesOf(pattern), since); got.Total != 0 {
			t.Errorf("after %d reads: %d refused shown as if exact", n, got.Total)
		}
		cancel()
	}
}
