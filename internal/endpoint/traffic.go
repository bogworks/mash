package endpoint

import (
	"context"
	"sync"
	"time"
)

// What the session's own connection to the server has carried, for mash status --detail: the NATS client counts the
// messages and the payload bytes in and out on its connection, and the session reads those counters. Nothing is sent to
// read them. A ring of one-minute samples gives the last hour.

// TrafficCounters are the connection's cumulative counters (nats.Statistics): messages and payload bytes, in and out.
type TrafficCounters struct {
	InMsgs, OutMsgs, InBytes, OutBytes uint64
}

// Traffic is the traffic of the last hour, and the seconds it covers (less than an hour until the session has run one).
// Bytes are message content (payload) only.
type Traffic struct {
	InMsgs   uint64 `json:"in_msgs"`
	OutMsgs  uint64 `json:"out_msgs"`
	InBytes  uint64 `json:"in_bytes"`
	OutBytes uint64 `json:"out_bytes"`
	WindowS  int64  `json:"window_s"`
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

// Add records a sample of the raw counters taken at at.
func (r *trafficRing) Add(at time.Time, raw TrafficCounters) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.offset = r.base(raw)
	r.last = raw
	r.samples = append(r.samples, trafficSample{at, raw.add(r.offset)})
	if len(r.samples) > trafficSamples {
		r.samples = append(r.samples[:0], r.samples[len(r.samples)-trafficSamples:]...)
	}
}

// LastHour is what the counters read now (raw, at now) are above the oldest sample no more than an hour old, and how
// long ago that sample was. ok is false when no sample is that recent: there is nothing to say.
func (r *trafficRing) LastHour(now time.Time, raw TrafficCounters) (TrafficCounters, time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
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

func (r *trafficRing) figures(now time.Time, raw TrafficCounters) (Traffic, bool) {
	c, window, ok := r.LastHour(now, raw)
	if !ok {
		return Traffic{}, false
	}
	return Traffic{c.InMsgs, c.OutMsgs, c.InBytes, c.OutBytes, int64(window / time.Second)}, true
}

func (e *Endpoint) trafficCounters() (TrafficCounters, bool) {
	if e.nc == nil {
		return TrafficCounters{}, false
	}
	s := e.nc.Stats()
	return TrafficCounters{s.InMsgs, s.OutMsgs, s.InBytes, s.OutBytes}, true
}

// Traffic is the traffic of this session's connection over the last hour, read now. ok is false before the first sample.
func (e *Endpoint) Traffic() (Traffic, bool) {
	raw, ok := e.trafficCounters()
	if !ok {
		return Traffic{}, false
	}
	return e.traffic.figures(time.Now(), raw)
}

// sampleTraffic takes a sample at start and then one every trafficEvery, until ctx ends. After each it records the
// figures with the hook state, which is where a shell on this machine reads them (SessionOnDisk).
func (e *Endpoint) sampleTraffic(ctx context.Context) {
	t := time.NewTicker(trafficEvery)
	defer t.Stop()
	for {
		if raw, ok := e.trafficCounters(); ok {
			now := time.Now()
			e.traffic.Add(now, raw)
			if tr, ok := e.traffic.figures(now, raw); ok {
				e.trafficSnap.Store(&tr)
				e.recordHookState(ctx)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
