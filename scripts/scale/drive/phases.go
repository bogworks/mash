package drive

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/screen"
)

// The waits of the run. None of them is a pass mark: those are the judge's.
const (
	bringUpWait   = 5 * time.Minute  // for every session to be up, with up to 100 endpoints: see Limits
	runLimit      = 45 * time.Minute // for the whole run, with up to 100 endpoints
	runLimitAdd   = 35 * time.Minute // more for 400 endpoints above that
	runLimitMost  = 80 * time.Minute // and never longer than this
	probeWait     = 2 * time.Minute  // for a prompt, off or on: a send ahead of it may wait 60 s for its answer
	answerWait    = 3 * time.Minute  // for the answer to a send
	drainWait     = 3 * time.Minute  // for accepted mail, after the last send
	catchUpWait   = 5 * time.Minute  // for the mail that waited for the endpoint that was off
	whoWait       = 20 * time.Second // for one mash who
	pollEvery     = 4 * time.Second  // between asks of mash who
	beforeLimit   = 5 * time.Second  // how long before a time limit mash who is asked again
	progressEvery = 10 * time.Second
	retryEvery    = 5 * time.Second   // between tries of a send not accepted while the server comes back
	retryFor      = 120 * time.Second // and until how long after the server's start it is tried
	// The pass marks of the judge, which say how long mash who is watched.
	offlineLimit = 90 * time.Second
	onlineLimit  = 120 * time.Second
	wakeQuiet    = 120 * time.Second
	quietSpare   = 5 * time.Second
)

// Limits are how long a run of n endpoints waits for its sessions, all together, to be up, and how long the whole run
// may take. Up to 100 endpoints they are 5 and 45 minutes.
func Limits(n int) (startUp, whole time.Duration) {
	startUp, whole = bringUpWait, runLimit
	if n > 100 {
		startUp = bringUpWait * time.Duration(n) / 100
		whole = min(runLimit+runLimitAdd*time.Duration(n-100)/400, runLimitMost)
	}
	return startUp, whole
}

// phases runs the six scenarios. It returns when they are done, or with why it could not go on.
func (r *run) phases(ctx context.Context, standin StandIn) (ferr error) {
	// The run goes on, so that the checks see what the loss did, but it ends with this error. Deferred first: it looks
	// after the sessions are closed.
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.ended != "" {
			ferr = errors.Join(ferr, stoppedBy("a test session ended", fmt.Errorf("%w: %s", errSessionEnded, r.ended)))
		}
	}()
	ctx, abort := context.WithCancelCause(ctx)
	defer abort(nil)
	r.abort = abort

	var closing sync.WaitGroup
	defer func() {
		for _, s := range r.sessions {
			if s.s != nil {
				closing.Add(1)
				go func() { defer closing.Done(); s.s.Close() }()
			}
		}
		closing.Wait()
	}()

	r.mu.Lock()
	for _, s := range r.plan.Sends {
		r.addLocked(record.Event{Planned: &s.Send})
	}
	r.mu.Unlock()

	stop := make(chan struct{})
	var ticking sync.WaitGroup
	ticking.Add(1)
	go func() {
		defer ticking.Done()
		t := time.NewTicker(progressEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				r.refresh(ctx)
				r.showProgress()
			case <-stop:
				return
			}
		}
	}()
	defer ticking.Wait()
	defer close(stop)

	err := r.bringUp(ctx, standin)
	for _, phase := range []func(context.Context) error{r.flow, r.wake, r.cut, r.outage, r.catchUp, r.end} {
		if err != nil || ctx.Err() != nil {
			break
		}
		err = phase(ctx)
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	r.showProgress()
	return err
}

func (r *run) bringUp(ctx context.Context, standin StandIn) error {
	r.step(ctx, screen.Starting(len(r.plan.Endpoints)))
	r.logf("starting %d sessions", len(r.plan.Endpoints))
	// In batches, so that sessions that start together do not fill the processors until their hooks time out. The plan's
	// spread order puts every machine into each batch.
	order := r.plan.SpreadOut()
	endpoints := map[string]record.Endpoint{}
	for _, e := range r.plan.Endpoints {
		endpoints[e.Address] = e
	}
	size := len(order)
	if r.batch > 0 {
		size = r.batch
	}
	wait, _ := Limits(len(order))
	by := time.Now().Add(wait)
	up, started := 0, 0
	for started < len(order) {
		batch := order[started:min(started+size, len(order))]
		for _, address := range batch {
			s, err := standin.Start(ctx, endpoints[address], func(p Report) { r.report(address, p) },
				func(err error) { r.abort(stoppedBy("a test session ended", err)) })
			if err != nil {
				return stoppedBy("a test session did not start", fmt.Errorf("the session of %s did not start: %w", address, err))
			}
			r.mu.Lock()
			r.sessions[address].s = s
			r.mu.Unlock()
		}
		for _, address := range batch {
			r.sessions[address].s.On()
		}
		started += len(batch)
		if !r.await(ctx, time.Until(by), func() bool {
			up = 0
			for _, s := range r.sessions {
				if s.on && !s.idleAt.IsZero() {
					up++
				}
			}
			return up == started
		}) {
			return stoppedBy("sessions did not come up",
				fmt.Errorf("%w: %d of %d; no mail was sent", errNotUp, up, len(r.sessions)))
		}
	}
	// A stand-in that cannot take a prompt is found now, not ten minutes on.
	first := r.sessions[r.plan.Endpoints[0].Address]
	r.mu.Lock()
	before := first.turns
	r.mu.Unlock()
	first.s.Prompt()
	if !r.await(ctx, probeWait, func() bool { return first.turns > before }) {
		return stoppedBy("a test session did not answer",
			errors.New("the stand-in did not answer a prompt; no mail was sent"))
	}
	r.showProgress()
	return nil
}

// flow is E2E-001: all up, then the flow mail.
func (r *run) flow(ctx context.Context) error {
	r.watch(ctx, time.Now(), onlineLimit, time.Now().Add(1)) // until all are listed, with no limit to meet
	r.moment(ctx, record.AllUp)
	list := r.sends(record.E2E001)
	r.step(ctx, screen.MailAmong(len(r.plan.Endpoints)))
	first := time.Now()
	r.sendAll(ctx, list, first, 0)
	// A minute past the judge's ten, so that a late mail is seen as late and not as missing.
	r.drain(ctx, list, drainWait, first.Add(plan.FlowFor+time.Minute))
	r.finish(ctx, record.E2E001)
	return nil
}

// quietLocked says that a session is up, idle and has nothing waiting.
func (r *run) quietLocked(address string) bool {
	s := r.sessions[address]
	if !s.on || s.idleAt.Before(s.arrivedAt) {
		return false
	}
	for mark := range r.accepted {
		if _, ok := r.arrived[mark]; !ok && r.planned[mark].To == address {
			return false
		}
	}
	return true
}

// idle records that a session is idle with nothing waiting, if it is.
func (r *run) idle(address string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.quietLocked(address) {
		r.addLocked(record.Event{Idle: &record.Idle{Endpoint: address, HookOn: r.sessions[address].hooked}})
	}
}

// wake is E2E-002.
func (r *run) wake(ctx context.Context) error {
	r.step(ctx, screen.NextWake(len(r.plan.Idle)))
	list := r.sends(record.E2E002)
	base := time.Now()
	var wg sync.WaitGroup
	for _, address := range r.plan.Idle {
		var mine []plan.Send // its task, then its fyi
		for _, s := range list {
			if s.To == address {
				mine = append(mine, s)
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.wakeOne(ctx, address, base, mine[0], mine[1])
		}()
	}
	wg.Wait()
	r.drain(ctx, list, drainWait, time.Time{})
	r.finish(ctx, record.E2E002)
	return nil
}

func (r *run) wakeOne(ctx context.Context, address string, base time.Time, task, fyi plan.Send) {
	if !sleepUntil(ctx, base.Add(task.At)) {
		return
	}
	r.step(ctx, screen.Waking(len(r.plan.Idle)))
	r.await(ctx, drainWait, func() bool { return r.quietLocked(address) })
	r.idle(address) // just before the mail, as is the one before the fyi
	r.issue(task)
	// Read, and idle again.
	r.await(ctx, drainWait, func() bool {
		_, got := r.arrived[task.Mark]
		return got && r.quietLocked(address)
	})
	if !sleepUntil(ctx, base.Add(fyi.At)) {
		return
	}
	r.idle(address)
	r.issue(fyi)
	r.await(ctx, answerWait, func() bool { return r.answeredLocked([]plan.Send{fyi}) })
	r.mu.Lock()
	sent, ok := r.answered[fyi.Mark]
	r.mu.Unlock()
	if !ok || !sleepUntil(ctx, sent.Add(wakeQuiet+quietSpare)) {
		return
	}
	// The quiet time is over: the session's next turn brings the fyi.
	r.sessions[address].s.Prompt()
}

// cut is E2E-003.
func (r *run) cut(ctx context.Context) error {
	m := r.plan.CutMachine
	r.step(ctx, screen.NextCut(m))
	if err := r.world.SilenceNetwork(ctx, m); err != nil {
		return stoppedBy("a machine was not cut off", err)
	}
	at := time.Now()
	r.fault(ctx, record.Fault{Action: record.NetworkCut, Machine: m}, at)
	list := r.sends(record.E2E003)
	sent := make(chan struct{})
	go func() { defer close(sent); r.sendAll(ctx, list, at, 0) }()
	restore := at.Add(plan.CutFor)
	r.watch(ctx, at, offlineLimit, restore.Add(-2*beforeLimit))
	r.moment(ctx, record.MachineCut)
	<-sent
	r.await(ctx, time.Until(restore), func() bool { return r.answeredLocked(list) })
	if !sleepUntil(ctx, restore) {
		return nil
	}
	if err := r.world.RestoreNetwork(ctx, m); err != nil {
		return stoppedBy("a machine was not restored", err)
	}
	at = time.Now()
	r.fault(ctx, record.Fault{Action: record.NetworkRestore, Machine: m}, at)
	r.watch(ctx, at, onlineLimit, time.Time{})
	r.drain(ctx, list, drainWait, time.Time{})
	r.finish(ctx, record.E2E003)
	return nil
}

func (r *run) serving(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	procs, err := r.world.Serving(cctx)
	switch {
	case err != nil:
		r.logf("%v", err)
	case len(procs) == 0:
		r.logf("no mash serve process was found")
	default:
		r.add(record.Event{Serving: &record.Serving{Processes: procs}})
	}
}

// outage is E2E-004. The sends before the stop are laid from the phase's start, those meant to be refused from the
// stop, and the rest from the start of the server, so that a slow stop or start moves them with it. The server is not
// started while a send meant to be refused still waits for its answer. The mail sent before the stop is fyi, which
// wakes nobody: its receivers are prompted once the server is back, and that is when they read it.
func (r *run) outage(ctx context.Context) error {
	var before, during, after []plan.Send
	for _, s := range r.sends(record.E2E004) {
		switch {
		case s.At < plan.StopAt:
			before = append(before, s)
		case s.ExpectRefused:
			during = append(during, s)
		default:
			after = append(after, s)
		}
	}
	r.step(ctx, screen.NextStop())
	base := time.Now()
	r.sendAll(ctx, before, base, 0)
	r.await(ctx, plan.StopAt, func() bool { return r.answeredLocked(before) })
	if !sleepUntil(ctx, base.Add(plan.StopAt)) {
		return nil
	}
	r.serving(ctx)
	if err := r.world.StopServer(ctx); err != nil {
		return stoppedBy("the server was not stopped", err)
	}
	stopped := time.Now()
	r.fault(ctx, record.Fault{Action: record.ServerStop}, stopped)
	r.sendAll(ctx, during, stopped, plan.StopAt)
	if !sleepUntil(ctx, stopped.Add(plan.StopFor)) {
		return nil
	}
	if !r.await(ctx, answerWait, func() bool { return r.answeredLocked(during) }) {
		r.logf("not every send to the stopped server was answered")
	}
	if err := r.world.StartServer(ctx); err != nil {
		return stoppedBy("the server was not started", err)
	}
	started := time.Now()
	r.fault(ctx, record.Fault{Action: record.ServerStart}, started)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		r.sendUntilTaken(ctx, after, started, plan.StopAt+plan.StopFor, started.Add(retryFor))
	}()
	r.watch(ctx, started, onlineLimit, time.Time{})
	r.moment(ctx, record.ServerBack)
	r.serving(ctx)
	prompted := map[string]bool{}
	for _, s := range before {
		if !prompted[s.To] {
			prompted[s.To] = true
			r.sessions[s.To].s.Prompt()
		}
	}
	<-sent
	r.drain(ctx, r.sends(record.E2E004), drainWait, time.Time{})
	r.serving(ctx)
	r.finish(ctx, record.E2E004)
	return nil
}

// catchUp is E2E-005.
func (r *run) catchUp(ctx context.Context) error {
	off := r.plan.Off
	s := r.sessions[off]
	r.step(ctx, screen.NextOff())
	r.mu.Lock()
	s.shouldBeOff = true
	r.mu.Unlock()
	s.s.Off()
	if !r.await(ctx, probeWait, func() bool { return !s.on }) {
		return stoppedBy("a test session did not end", fmt.Errorf("the session of %s did not end", off))
	}
	at := time.Now()
	r.fault(ctx, record.Fault{Action: record.EndpointStop, Endpoint: off}, at)
	r.watch(ctx, at, offlineLimit, at.Add(1))
	list := r.sends(record.E2E005)
	r.sendAll(ctx, list, time.Now(), 0)
	if !r.await(ctx, answerWait, func() bool { return r.answeredLocked(list) }) {
		r.logf("not every send to %s was answered", off)
	}
	r.mu.Lock()
	s.shouldBeOff = false
	r.mu.Unlock()
	// The fault says the session came on no later than any mail it is handed.
	at = time.Now()
	s.s.On()
	if !r.await(ctx, probeWait, func() bool { return s.on }) {
		return stoppedBy("a test session did not come back", fmt.Errorf("the session of %s did not come on", off))
	}
	r.fault(ctx, record.Fault{Action: record.EndpointStart, Endpoint: off}, at)
	r.watch(ctx, at, onlineLimit, at.Add(1))
	r.drain(ctx, list, catchUpWait, time.Time{})
	r.finish(ctx, record.E2E005)
	return nil
}

// end is the last moment of E2E-006.
func (r *run) end(ctx context.Context) error {
	// The end is asked after the last mail: what a phase gave up on may still be on its way.
	r.await(ctx, drainWait, func() bool { return r.arrivedLocked(r.plan.Sends) })
	r.step(ctx, screen.Checking())
	r.watch(ctx, time.Now(), onlineLimit, time.Now().Add(1))
	r.moment(ctx, record.End)
	r.mu.Lock()
	all := r.moments == 4
	r.mu.Unlock()
	if all {
		r.finish(ctx, record.E2E006)
	}
	return nil
}
