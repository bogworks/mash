package endpoint

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func c(in, out, inB, outB uint64) TrafficCounters { return TrafficCounters{in, out, inB, outB} }

func TestTrafficRingWindowUnderAnHour(t *testing.T) {
	var r trafficRing
	r.Add(t0, c(10, 10, 1000, 1000))
	r.Add(t0.Add(time.Minute), c(20, 25, 1500, 2000))
	got, window, ok := r.LastHour(t0.Add(7*time.Minute), c(110, 112, 11000, 12000))
	if !ok || window != 7*time.Minute || got != c(100, 102, 10000, 11000) {
		t.Errorf("got %+v %v %v", got, window, ok)
	}
}

func TestTrafficRingNoSampleNoFigures(t *testing.T) {
	var r trafficRing
	if _, _, ok := r.LastHour(t0, c(1, 1, 1, 1)); ok {
		t.Error("figures before the first sample")
	}
}

func TestTrafficRingFullRing(t *testing.T) {
	var r trafficRing
	for i := 0; i <= 60; i++ { // the sample at start and one a minute for an hour
		r.Add(t0.Add(time.Duration(i)*time.Minute), c(uint64(i)*10, uint64(i)*10, uint64(i)*100, uint64(i)*100))
	}
	// the ring holds 60 samples, so the one at start is gone and the oldest kept is minute 1
	got, window, _ := r.LastHour(t0.Add(60*time.Minute), c(600, 600, 6000, 6000))
	if window != 59*time.Minute || got != c(590, 590, 5900, 5900) {
		t.Errorf("got %+v %v", got, window)
	}
}

func TestTrafficRingDropsOlderThanAnHour(t *testing.T) {
	var r trafficRing
	for i := 0; i < 90; i++ {
		r.Add(t0.Add(time.Duration(i)*time.Minute), c(uint64(i), 0, uint64(i), 0))
	}
	if n := len(r.samples); n != 60 {
		t.Fatalf("ring holds %d", n)
	}
	// asked at minute 89: the oldest kept sample, minute 30, is within the hour
	got, window, _ := r.LastHour(t0.Add(89*time.Minute), c(89, 0, 89, 0))
	if window != 59*time.Minute || got.InMsgs != 59 {
		t.Errorf("got %+v %v", got, window)
	}
	// asked 30 minutes later, samples more than an hour old are not used: the oldest within it is minute 59
	got, window, _ = r.LastHour(t0.Add(119*time.Minute), c(119, 0, 119, 0))
	if window != time.Hour || got.InMsgs != 60 {
		t.Errorf("later: got %+v %v", got, window)
	}
	// every sample is older than an hour (no sampler ran): nothing to say
	got, window, ok := r.LastHour(t0.Add(5*time.Hour), c(500, 0, 500, 0))
	if ok || window != 0 || got != (TrafficCounters{}) {
		t.Errorf("stale: %+v %v %v", got, window, ok)
	}
}

func TestTrafficRingSampleExactlyAnHourOldIsKept(t *testing.T) {
	var r trafficRing
	r.Add(t0, c(5, 0, 50, 0))
	got, window, ok := r.LastHour(t0.Add(time.Hour), c(15, 0, 150, 0))
	if !ok || window != time.Hour || got.InMsgs != 10 {
		t.Errorf("got %+v %v %v", got, window, ok)
	}
}

func TestTrafficRingCounterReset(t *testing.T) {
	var r trafficRing
	r.Add(t0, c(100, 100, 5000, 5000))
	r.Add(t0.Add(time.Minute), c(150, 150, 6000, 6000))
	// the connection object was replaced: its counters start again from 0
	r.Add(t0.Add(2*time.Minute), c(10, 10, 300, 300))
	got, window, _ := r.LastHour(t0.Add(3*time.Minute), c(30, 40, 800, 900))
	// a lower value is a new base: what came before the reset stays counted and the new counts add on
	if window != 3*time.Minute || got != c(80, 90, 1800, 1900) {
		t.Errorf("got %+v %v", got, window)
	}
	// a reading lower than the last sample, before a new sample is taken, is also a new base
	got, _, _ = r.LastHour(t0.Add(3*time.Minute), c(5, 5, 100, 100))
	if got != c(65, 65, 1400, 1400) {
		t.Errorf("unsampled reset: %+v", got)
	}
}
