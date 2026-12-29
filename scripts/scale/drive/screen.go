package drive

import (
	"context"
	"time"

	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/screen"
)

// hosts is how many hosts the run's containers are on: the rig makes them all on the one it runs on.
const hosts = 1

// expected is about how long a run takes, the building of the machines included.
const expected = 35 * time.Minute

// step says what the run is doing now, in package screen's words, and shows it if that changed.
func (r *run) step(ctx context.Context, words string) {
	r.mu.Lock()
	if r.now == words {
		r.mu.Unlock()
		return
	}
	r.now, r.outageOf = words, 0
	r.changedLocked()
	r.mu.Unlock()
	r.turn(ctx)
}

// changedLocked begins a step or a fault: turn must follow it.
func (r *run) changedLocked() {
	r.changedAt = time.Now()
	r.turning++
}

// turn asks mash who for a new step's first row, unless the server is stopped, and shows that row.
func (r *run) turn(ctx context.Context) {
	r.mu.Lock()
	stopped := r.stopped
	r.mu.Unlock()
	if !stopped {
		r.ask(ctx, record.Poll)
	}
	r.mu.Lock()
	r.turning--
	r.mu.Unlock()
	r.showProgress()
}

// refresh asks mash who again when the answer held is old, so that a long step does not show an old number.
func (r *run) refresh(ctx context.Context) {
	r.mu.Lock()
	due := !r.stopped && r.turning == 0 && time.Since(r.answeredAt) >= progressEvery
	r.mu.Unlock()
	if due {
		r.ask(ctx, record.Poll)
	}
}

// showProgress gives the screen one row.
func (r *run) showProgress() {
	r.screenMu.Lock()
	defer r.screenMu.Unlock()
	r.mu.Lock()
	if r.turning > 0 { // the row of the new step waits for its answer
		r.mu.Unlock()
		return
	}
	p := screen.Progress{Elapsed: time.Since(r.start), Accepted: len(r.accepted), Now: r.now}
	for mark := range r.accepted {
		if _, ok := r.arrived[mark]; ok {
			p.Arrived++
		}
	}
	p.OnTheWay = p.Accepted - p.Arrived
	// Only what mash who has answered since the last step or fault; nobody while the server is stopped.
	if !r.stopped && !r.askedAt.Before(r.changedAt) {
		p.Online = r.listedOn
	}
	if r.outageOf != 0 {
		p.For, p.Of = time.Since(r.brokenSince), r.outageOf
	}
	r.mu.Unlock()
	r.screen.Progress(p)
}

// fault records a fault that has taken effect and shows it.
func (r *run) fault(ctx context.Context, f record.Fault, at time.Time) {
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
		r.stopped = false
		r.now = screen.ServerBack(len(r.plan.Endpoints))
	case record.EndpointStop:
		r.now = screen.MailboxOff(r.plan.Profile.WaitingMails)
	case record.EndpointStart:
		r.now = screen.MailboxBack(r.plan.Profile.WaitingMails)
	}
	r.brokenSince = time.Now()
	r.changedLocked()
	r.addLocked(record.Event{Time: at, Fault: &f})
	r.logf("%s %d %s", f.Action, f.Machine, f.Endpoint)
	r.mu.Unlock()
	r.turn(ctx)
}
