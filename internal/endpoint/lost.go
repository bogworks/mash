package endpoint

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/store"
)

// The mail an inbox removed unread is a number that reading never lowers, and the server keeps no time for it
// (ADR 0319). So serve records what status has said for long enough. Status only reads the record.

const (
	// lostToldFile is one line "<stream id> <number told> <number last seen> <unix time it was seen, 0 when told>".
	lostToldFile = "lost-told"

	lostTimeout = 5 * time.Second
)

// LostTold is how long status says mail that was removed unread, from when serve saw it.
const LostTold = 7 * 24 * time.Hour

// lostEvery is how often a running serve looks at the number.
const lostEvery = time.Hour

// LostClock is the time serve dates lost mail and old refused mail by; a test sets it.
var LostClock = time.Now

type lostRecord struct {
	base, count uint64
	since       time.Time // zero when count is told
}

// readLost reads the record of the stream with identity id: a missing or damaged one, or one of another stream, has
// told nothing.
func readLost(path, id string) lostRecord {
	line, _, _ := strings.Cut(readSmall(path), "\n")
	f := strings.Fields(line)
	if len(f) != 4 || f[0] != id {
		return lostRecord{}
	}
	base, err1 := strconv.ParseUint(f[1], 10, 64)
	count, err2 := strconv.ParseUint(f[2], 10, 64)
	unix, err3 := strconv.ParseInt(f[3], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || base > count {
		return lostRecord{}
	}
	r := lostRecord{base: base, count: count}
	if unix != 0 {
		r.since = time.Unix(unix, 0)
	}
	return r
}

// untoldLost is how many of the n messages lost are still to be told.
func (e *Endpoint) untoldLost(id string, n uint64) uint64 {
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return n
	}
	if base := readLost(filepath.Join(dir, lostToldFile), id).base; n > base {
		return n - base
	}
	return 0
}

// recordLost looks at the number lost and brings the record up to now. It reports whether the server was read; a
// record that cannot be written stops nothing.
func (e *Endpoint) recordLost(ctx context.Context) bool {
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, lostTimeout)
	defer cancel()
	// not e.inbox: that would take the handle kept for the consumer's start
	s, err := e.js.Stream(ctx, e.ident.InboxStream())
	if err != nil {
		return false
	}
	var n uint64
	if info := s.CachedInfo(); info.State.FirstSeq > 1 { // else nothing was removed, and the consumer is not asked
		in, _, err := inboxState(ctx, s)
		if err != nil {
			return false
		}
		n = store.Eviction(in).Unread
	}
	p, id, now := filepath.Join(dir, lostToldFile), streamIdentity(s.CachedInfo()), LostClock()
	r := readLost(p, id)
	was := r
	if !r.since.IsZero() && now.Sub(r.since) >= LostTold {
		r.base, r.since = r.count, time.Time{}
	}
	if n < r.base { // a redelivery counts as a delivery, so the number can fall
		r = lostRecord{base: n, count: n}
	}
	if n < r.count { // fell, not below the told number: a later rise from here is new loss, dated anew
		r.count = n
		if n == r.base {
			r.since = time.Time{}
		}
	}
	if n > r.count {
		r.count, r.since = n, now
	}
	if r != was {
		var since int64
		if !r.since.IsZero() {
			since = r.since.Unix()
		}
		line := id + " " + strconv.FormatUint(r.base, 10) + " " + strconv.FormatUint(r.count, 10) + " " + strconv.FormatInt(since, 10) + "\n"
		if err := replaceFile(p, []byte(line)); err != nil {
			e.log.Printf("mash: recording removed mail: %v", err)
		}
	}
	return true
}
