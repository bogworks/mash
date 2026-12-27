package endpoint

import (
	"context"
	"sync"
	"time"

	"github.com/bogworks/mash/internal/delivery"
)

// What the session's own connection to the server has carried, for mash status --detail: the NATS client counts the
// messages and the message bytes in and out on its connection, and the session reads those counters. Nothing is sent to
// read them. A ring of one-minute samples gives the last hour.

// TrafficCounters are the connection's cumulative counters (nats.Statistics): messages and message bytes (headers and content), in and out.
type TrafficCounters struct {
	InMsgs, OutMsgs, InBytes, OutBytes uint64
}

// trafficSamples is how many one-minute samples the ring keeps.
const trafficSamples = 60

// trafficEvery is how often the session samples its connection (tests shorten it).
var trafficEvery = time.Minute

type trafficSample struct {
	at time.Time
	c  TrafficCounters // adjusted: counts on through a reset of the connection's own counters
}

// trafficRing keeps the last trafficSamples samples of cumulative counters. A counter that reads lower than the one
// before it means the connection object was replaced and counts from zero again: the ring takes that as a new base and
// adds what was counted before it, so the totals keep growing. The zero value is an empty ring.
type trafficRing struct {
	mu      sync.Mutex
	samples []trafficSample
	offset  TrafficCounters // added to the connection's readings
	last    TrafficCounters // the last raw reading
}

func (a TrafficCounters) add(b TrafficCounters) TrafficCounters {
	return TrafficCounters{a.InMsgs + b.InMsgs, a.OutMsgs + b.OutMsgs, a.InBytes + b.InBytes, a.OutBytes + b.OutBytes}
}

func (a TrafficCounters) sub(b TrafficCounters) TrafficCounters {
	return TrafficCounters{a.InMsgs - b.InMsgs, a.OutMsgs - b.OutMsgs, a.InBytes - b.InBytes, a.OutBytes - b.OutBytes}
}

func (a TrafficCounters) below(b TrafficCounters) bool {
	return a.InMsgs < b.InMsgs || a.OutMsgs < b.OutMsgs || a.InBytes < b.InBytes || a.OutBytes < b.OutBytes
}

// base is the offset for a raw reading: the standing one, plus the last reading when raw is lower than it. Callers hold mu.
func (r *trafficRing) base(raw TrafficCounters) TrafficCounters {
	if raw.below(r.last) {
		return r.offset.add(r.last)
	}
	return r.offset
}

// TrafficReader reads the connection's counters now; ok is false when there is no connection. The ring calls it while
// it holds its lock, so a reading is never older than one the ring has already taken.
type TrafficReader func() (TrafficCounters, bool)

// add records a sample of raw at at. Callers hold mu.
func (r *trafficRing) add(at time.Time, raw TrafficCounters) {
	r.offset = r.base(raw)
	r.last = raw
	r.samples = append(r.samples, trafficSample{at, raw.add(r.offset)})
	if len(r.samples) > trafficSamples {
		r.samples = append(r.samples[:0], r.samples[len(r.samples)-trafficSamples:]...)
	}
}

// lastHour is what raw (read at now) is above the oldest sample no more than an hour old, and how long ago that sample
// was. Callers hold mu.
func (r *trafficRing) lastHour(now time.Time, raw TrafficCounters) (TrafficCounters, time.Duration, bool) {
	for _, s := range r.samples {
		if age := now.Sub(s.at); age <= time.Hour {
			if age < 0 {
				age = 0
			}
			return raw.add(r.base(raw)).sub(s.c), age, true
		}
	}
	return TrafficCounters{}, 0, false
}

func trafficFigures(c TrafficCounters, window time.Duration) delivery.Traffic {
	return delivery.Traffic{InMsgs: c.InMsgs, OutMsgs: c.OutMsgs, InBytes: c.InBytes, OutBytes: c.OutBytes, WindowS: int64(window / time.Second)}
}

// Add records a sample of the counters read (under the lock) at at. It records nothing when read has no counters.
func (r *trafficRing) Add(at time.Time, read TrafficReader) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if raw, ok := read(); ok {
		r.add(at, raw)
	}
}

// LastHour is what the counters read now (read under the lock, at now) are above the oldest sample no more than an hour
// old, and how long ago that sample was. ok is false when read has no counters or no sample is that recent: there is
// nothing to say.
func (r *trafficRing) LastHour(now time.Time, read TrafficReader) (TrafficCounters, time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	raw, ok := read()
	if !ok {
		return TrafficCounters{}, 0, false
	}
	return r.lastHour(now, raw)
}

func (r *trafficRing) figures(now time.Time, read TrafficReader) (delivery.Traffic, bool) {
	c, window, ok := r.LastHour(now, read)
	if !ok {
		return delivery.Traffic{}, false
	}
	return trafficFigures(c, window), true
}

// Sample records a sample at now and returns the figures, both from one reading taken under the lock.
func (r *trafficRing) Sample(now time.Time, read TrafficReader) (delivery.Traffic, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	raw, ok := read()
	if !ok {
		return delivery.Traffic{}, false
	}
	r.add(now, raw)
	c, window, ok := r.lastHour(now, raw)
	if !ok {
		return delivery.Traffic{}, false
	}
	return trafficFigures(c, window), true
}

func (e *Endpoint) trafficCounters() (TrafficCounters, bool) {
	if e.nc == nil {
		return TrafficCounters{}, false
	}
	s := e.nc.Stats()
	return TrafficCounters{s.InMsgs, s.OutMsgs, s.InBytes, s.OutBytes}, true
}

// Traffic is the traffic of this session's connection over the last hour, read now. ok is false before the first sample.
func (e *Endpoint) Traffic() (delivery.Traffic, bool) {
	return e.traffic.figures(time.Now(), e.trafficCounters)
}

// sampleTraffic takes a sample at start and then one every trafficEvery, until ctx ends. After each it records the
// figures with the hook state, which is where a shell on this machine reads them (SessionOnDisk). On the same ticks,
// at start and then every lostEvery, it looks at the mail removed unread (lost.go).
func (e *Endpoint) sampleTraffic(ctx context.Context) {
	t := time.NewTicker(trafficEvery)
	defer t.Stop()
	var lookedLost time.Time
	for {
		if time.Since(lookedLost) >= lostEvery && e.recordLost(ctx) {
			lookedLost = time.Now()
		}
		if tr, ok := e.traffic.Sample(time.Now(), e.trafficCounters); ok {
			e.trafficSnap.Store(&tr)
			e.recordHookState(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
