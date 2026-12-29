package drive

import (
	"time"

	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/screen"
)

// hosts is how many hosts the run's containers are on: the rig makes them all on the one it runs on.
const hosts = 1

// step says what the run is doing now, in package screen's words, and shows it at once if that changed.
func (r *run) step(words string) {
	r.mu.Lock()
	changed := r.now != words
	r.now, r.outageOf = words, 0
	r.mu.Unlock()
	if changed {
		r.showProgress()
	}
}

// showProgress gives the screen one row.
func (r *run) showProgress() {
	r.screenMu.Lock()
	defer r.screenMu.Unlock()
	r.mu.Lock()
	p := screen.Progress{Elapsed: time.Since(r.start), Accepted: len(r.accepted), Now: r.now}
	for mark := range r.accepted {
		if _, ok := r.arrived[mark]; ok {
			p.Arrived++
		}
	}
	p.Waiting = p.Accepted - p.Arrived
	// While the server is stopped, and after its start until mash who has answered, nobody is known to be online.
	if !r.stopped && !r.unasked {
		for _, e := range r.plan.Endpoints {
			if r.sessions[e.Address].on && e.Machine != r.cutMachine {
				p.Online++
			}
		}
		// A recent answer of mash who says more than the run's own count.
		if r.listedAt.After(r.brokenSince) && time.Since(r.listedAt) < progressEvery {
			p.Online = r.listedOn
		}
	}
	if r.outageOf != 0 {
		p.For, p.Of = time.Since(r.brokenSince), r.outageOf
	}
	r.mu.Unlock()
	r.screen.Progress(p)
}

// fault records a fault that has taken effect and shows it.
func (r *run) fault(f record.Fault, at time.Time) {
	r.mu.Lock()
	r.outageOf = 0
	switch f.Action {
	case record.NetworkCut:
		r.cutMachine = f.Machine
		r.now, r.outageOf = screen.CutOff(f.Machine), plan.CutFor
	case record.NetworkRestore:
		r.cutMachine = 0
		r.now = screen.MachineBack(f.Machine)
	case record.ServerStop:
		r.stopped = true
		r.now, r.outageOf = screen.ServerStopped(), plan.StopFor
	case record.ServerStart:
		r.stopped, r.unasked = false, true
		r.now = screen.ServerBack(len(r.plan.Endpoints))
	case record.EndpointStop:
		r.now = screen.MailboxOff(r.plan.Profile.WaitingMails)
	case record.EndpointStart:
		r.now = screen.MailboxBack(r.plan.Profile.WaitingMails)
	}
	r.brokenSince = time.Now()
	r.addLocked(record.Event{Time: at, Fault: &f})
	r.logf("%s %d %s", f.Action, f.Machine, f.Endpoint)
	r.mu.Unlock()
	r.showProgress()
}
