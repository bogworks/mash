package endpoint

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func c(in, out, inB, outB uint64) TrafficCounters { return TrafficCounters{in, out, inB, outB} }

// rd is a reader that returns the counters v.
func rd(v TrafficCounters) TrafficReader { return func() (TrafficCounters, bool) { return v, true } }

func TestTrafficRingWindowUnderAnHour(t *testing.T) {
	var r trafficRing
	r.Add(t0, rd(c(10, 10, 1000, 1000)))
	r.Add(t0.Add(time.Minute), rd(c(20, 25, 1500, 2000)))
	got, window, ok := r.LastHour(t0.Add(7*time.Minute), rd(c(110, 112, 11000, 12000)))
	if !ok || window != 7*time.Minute || got != c(100, 102, 10000, 11000) {
		t.Errorf("got %+v %v %v", got, window, ok)
	}
}

func TestTrafficRingNoSampleNoFigures(t *testing.T) {
	var r trafficRing
	if _, _, ok := r.LastHour(t0, rd(c(1, 1, 1, 1))); ok {
		t.Error("figures before the first sample")
	}
}

func TestTrafficRingFullRing(t *testing.T) {
	var r trafficRing
	for i := 0; i <= 60; i++ { // the sample at start and one a minute for an hour
		r.Add(t0.Add(time.Duration(i)*time.Minute), rd(c(uint64(i)*10, uint64(i)*10, uint64(i)*100, uint64(i)*100)))
	}
	// the ring holds 60 samples, so the one at start is gone and the oldest kept is minute 1
	got, window, _ := r.LastHour(t0.Add(60*time.Minute), rd(c(600, 600, 6000, 6000)))
	if window != 59*time.Minute || got != c(590, 590, 5900, 5900) {
		t.Errorf("got %+v %v", got, window)
	}
}

func TestTrafficRingDropsOlderThanAnHour(t *testing.T) {
	var r trafficRing
	for i := 0; i < 90; i++ {
		r.Add(t0.Add(time.Duration(i)*time.Minute), rd(c(uint64(i), 0, uint64(i), 0)))
	}
	if n := len(r.samples); n != 60 {
		t.Fatalf("ring holds %d", n)
	}
	// asked at minute 89: the oldest kept sample, minute 30, is within the hour
	got, window, _ := r.LastHour(t0.Add(89*time.Minute), rd(c(89, 0, 89, 0)))
	if window != 59*time.Minute || got.InMsgs != 59 {
		t.Errorf("got %+v %v", got, window)
	}
	// asked 30 minutes later, samples more than an hour old are not used: the oldest within it is minute 59
	got, window, _ = r.LastHour(t0.Add(119*time.Minute), rd(c(119, 0, 119, 0)))
	if window != time.Hour || got.InMsgs != 60 {
		t.Errorf("later: got %+v %v", got, window)
	}
	// every sample is older than an hour (no sampler ran): nothing to say
	got, window, ok := r.LastHour(t0.Add(5*time.Hour), rd(c(500, 0, 500, 0)))
	if ok || window != 0 || got != (TrafficCounters{}) {
		t.Errorf("stale: %+v %v %v", got, window, ok)
	}
}

func TestTrafficRingSampleExactlyAnHourOldIsKept(t *testing.T) {
	var r trafficRing
	r.Add(t0, rd(c(5, 0, 50, 0)))
	got, window, ok := r.LastHour(t0.Add(time.Hour), rd(c(15, 0, 150, 0)))
	if !ok || window != time.Hour || got.InMsgs != 10 {
		t.Errorf("got %+v %v %v", got, window, ok)
	}
}

func TestTrafficRingCounterReset(t *testing.T) {
	var r trafficRing
	r.Add(t0, rd(c(100, 100, 5000, 5000)))
	r.Add(t0.Add(time.Minute), rd(c(150, 150, 6000, 6000)))
	// the connection object was replaced: its counters start again from 0
	r.Add(t0.Add(2*time.Minute), rd(c(10, 10, 300, 300)))
	got, window, _ := r.LastHour(t0.Add(3*time.Minute), rd(c(30, 40, 800, 900)))
	// a lower value is a new base: what came before the reset stays counted and the new counts add on
	if window != 3*time.Minute || got != c(80, 90, 1800, 1900) {
		t.Errorf("got %+v %v", got, window)
	}
	// a reading lower than the last sample, before a new sample is taken, is also a new base
	got, _, _ = r.LastHour(t0.Add(3*time.Minute), rd(c(5, 5, 100, 100)))
	if got != c(65, 65, 1400, 1400) {
		t.Errorf("unsampled reset: %+v", got)
	}
}

func TestTrafficRingNoCountersNoSampleNoFigures(t *testing.T) {
	var r trafficRing
	none := func() (TrafficCounters, bool) { return TrafficCounters{}, false }
	r.Add(t0, none)
	if len(r.samples) != 0 {
		t.Error("a sample without counters")
	}
	r.Add(t0, rd(c(1, 1, 1, 1)))
	if _, _, ok := r.LastHour(t0, none); ok {
		t.Error("figures without counters")
	}
	if _, ok := r.Sample(t0, none); ok || len(r.samples) != 1 {
		t.Error("Sample without counters")
	}
}

// The counters are read under the ring's lock, so a reading that the ring uses is never older than one it has taken:
// however Add and the figures interleave, a rising sequence is never taken for a reset and the totals never pass the
// true delta.
func TestTrafficRingReadUnderLockNeverFakesAReset(t *testing.T) {
	c1, c2 := c(100, 100, 1000, 1000), c(150, 160, 1700, 1800)
	// the connection's counters are a single value that moves on; each read returns what it holds when the ring asks
	var cur TrafficCounters
	read := func() (TrafficCounters, bool) { return cur, true }
	var r trafficRing
	cur = c(0, 0, 0, 0)
	r.Add(t0, read)

	// a figures call, then a sampler Add: the figures read c1 and the sample reads c2 (later)
	cur = c1
	got, _, _ := r.LastHour(t0.Add(time.Minute), read)
	cur = c2
	r.Add(t0.Add(time.Minute), read)
	if got != c1 {
		t.Errorf("figures at c1: %+v", got)
	}
	got, _, _ = r.LastHour(t0.Add(2*time.Minute), read)
	if got != c2 {
		t.Errorf("figures at c2 after the sample: %+v, want %+v", got, c2)
	}

	// the reverse: the sampler adds c3 first, then a figures call that reads c3 or later, never an earlier reading
	c3, c4 := c(200, 200, 2000, 2000), c(210, 205, 2100, 2050)
	cur = c3
	r.Add(t0.Add(3*time.Minute), read)
	cur = c4
	got, _, _ = r.LastHour(t0.Add(4*time.Minute), read)
	if got != c4 {
		t.Errorf("figures at c4: %+v, want %+v (a jump means a reset was assumed)", got, c4)
	}
	if r.offset != c(0, 0, 0, 0) {
		t.Errorf("offset %+v: a rising sequence was taken for a reset", r.offset)
	}

	// Sample adds and returns figures from the same reading
	cur = c(300, 300, 3000, 3000)
	tr, ok := r.Sample(t0.Add(5*time.Minute), read)
	if !ok || tr.InMsgs != 300 || tr.OutBytes != 3000 || tr.WindowS != 300 {
		t.Errorf("Sample: %+v %v", tr, ok)
	}
}
