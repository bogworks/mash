package rig

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// Usage is what one container used. It is reported, not judged.
type Usage struct {
	Name       string  // "server", "machine 1", ...
	PeakMemory int64   // bytes, with the file cache the kernel charges to the container
	PeakCPUs   float64 // the busiest interval between two samples, in processors
	OOMKills   int64   // processes the kernel killed for the memory cap
}

type cgroupSample struct {
	peak, current, cpuUsec, oomKills int64
	at                               time.Time
}

type sampler struct {
	mu     sync.Mutex
	last   map[string]cgroupSample
	used   map[string]*Usage
	cancel context.CancelFunc
	done   chan struct{}
}

const sampleScript = `cd /sys/fs/cgroup || exit 1
[ -r memory.peak ] && { read -r v < memory.peak; echo "peak $v"; }
read -r v < memory.current; echo "current $v"
while read -r k v; do echo "$k $v"; done < cpu.stat
while read -r k v; do echo "$k $v"; done < memory.events`

func parseSample(out string, at time.Time) cgroupSample {
	s := cgroupSample{at: at}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(line, " ")
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "peak":
			s.peak = n
		case "current":
			s.current = n
		case "usage_usec":
			s.cpuUsec = n
		case "oom_kill":
			s.oomKills = n
		}
	}
	return s
}

func (p *sampler) add(name string, s cgroupSample) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used == nil {
		p.used, p.last = map[string]*Usage{}, map[string]cgroupSample{}
	}
	u := p.used[name]
	if u == nil {
		u = &Usage{Name: name}
		p.used[name] = u
	}
	u.PeakMemory = max(u.PeakMemory, s.peak, s.current)
	u.OOMKills = max(u.OOMKills, s.oomKills)
	if l, ok := p.last[name]; ok {
		if d := s.at.Sub(l.at).Microseconds(); d > 0 {
			u.PeakCPUs = max(u.PeakCPUs, float64(s.cpuUsec-l.cpuUsec)/float64(d))
		}
	}
	p.last[name] = s
}

// Sample reads every container's use now. The rig does it by itself every Config.SampleEvery.
func (r *Rig) Sample(ctx context.Context) {
	names, ids := []string{"server"}, []string{r.server}
	for m, id := range r.machines {
		names, ids = append(names, fmt.Sprintf("machine %d", m+1)), append(ids, id)
	}
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			out, err := r.execIn(cctx, id, nil, "sh", "-c", sampleScript)
			if err == nil {
				r.usage.add(names[i], parseSample(out, time.Now()))
			}
		}()
	}
	wg.Wait()
}

func (r *Rig) startSampling() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.usage.cancel, r.usage.done = cancel, done
	go func() {
		defer close(done)
		t := time.NewTicker(r.cfg.SampleEvery)
		defer t.Stop()
		for {
			r.Sample(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// stopSampling is called only under r.closing.
func (r *Rig) stopSampling() {
	if r.usage.cancel != nil {
		r.usage.cancel()
		<-r.usage.done
		r.usage.cancel = nil
	}
}

// Usage is the peaks so far, the server first. A container never sampled is not in it.
func (r *Rig) Usage() []Usage {
	r.usage.mu.Lock()
	defer r.usage.mu.Unlock()
	var out []Usage
	for _, u := range r.usage.used {
		out = append(out, *u)
	}
	slices.SortFunc(out, func(a, b Usage) int {
		if (a.Name == "server") != (b.Name == "server") {
			if a.Name == "server" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// Measurements is Usage as the record holds it.
func Measurements(usage []Usage) []record.Measurement {
	var out []record.Measurement
	for _, u := range usage {
		out = append(out,
			record.Measurement{Name: u.Name + " peak memory", Value: strconv.FormatInt(u.PeakMemory>>20, 10), Unit: "MiB"},
			record.Measurement{Name: u.Name + " peak processor use", Value: strconv.FormatFloat(u.PeakCPUs, 'f', 2, 64), Unit: "CPUs"})
		if u.OOMKills > 0 {
			out = append(out, record.Measurement{Name: u.Name + " killed for memory", Value: strconv.FormatInt(u.OOMKills, 10)})
		}
	}
	return out
}
