// Package plan is the scale run's sending plan: every send of the mail phases,
// fixed before the run starts. The same profile gives the same plan.
package plan

import (
	"fmt"
	"slices"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// The times of the faults, which the offsets of the sends are laid around.
const (
	CutFor  = 3 * time.Minute  // E2E-003: the network is cut from offset 0 for this long
	StopAt  = 30 * time.Second // E2E-004: the server is stopped at this offset
	StopFor = 3 * time.Minute  // and started again this much later
	FlowFor = 10 * time.Minute // E2E-001: from its first send to its last arrival
	FYIAt   = 90 * time.Second // E2E-002: the fyi mails start at this offset
	AfterBy = 70 * time.Second // E2E-004: the mails after the restart are sent within this
	OffFor  = 2 * time.Minute  // E2E-005: the mails to the endpoint that is off are sent within this
)

const (
	outageWaiting = 20 // accepted before the stop
	outageRefused = 10 // sent while the server is stopped: extra to Profile.StopMails
	// fewSenders send the mail whose order shows: each sends many to one receiver.
	fewSenders = 10
)

// Send is one planned send: what goes into the ledger, and what only the
// driver needs.
type Send struct {
	record.Send
	At     time.Duration // earliest time of the send, from the start of its phase
	Urgent bool          // no send of this plan is urgent
}

// Plan is the whole run's mail.
type Plan struct {
	Profile    record.Profile
	Endpoints  []record.Endpoint // as record.Endpoints gives them
	Mailbox    string            // gets many of E2E-001's mails
	Off        string            // is off during E2E-005 until every send of it is accepted
	Idle       []string          // are idle in E2E-002
	CutMachine int               // loses its network in E2E-003
	Sends      []Send            // by phase, then by At

	// spreadOut is the addresses with one of each machine in turn, so that
	// neighbours are on different machines.
	spreadOut []string
}

// SpreadOut is the addresses of Endpoints with one of each machine in turn.
func (p Plan) SpreadOut() []string { return slices.Clone(p.spreadOut) }

// Body is the whole text of the mail with this mark. It is one line, so that it
// reads the same when it is shown quoted.
func Body(mark string) string {
	return "Scale test mail " + mark + ". Nothing to do."
}

// Write puts every send of the plan into the ledger as planned, the refused
// ones too.
func (p Plan) Write(w *record.Writer) error {
	for _, s := range p.Sends {
		if err := w.Append(record.Event{Planned: &s.Send}); err != nil {
			return err
		}
	}
	return nil
}

// New makes the plan for a profile: record.Standard(), with other Endpoints and
// Machines for another size. The mail counts are fixed.
func New(profile record.Profile) (Plan, error) {
	counts := record.Standard()
	counts.Endpoints, counts.Machines = profile.Endpoints, profile.Machines
	if profile != counts {
		return Plan{}, fmt.Errorf("profile: only endpoints and machines may differ from record.Standard()")
	}
	// Three machines, so that two can still mail each other when one is cut.
	n, machines := profile.Endpoints, profile.Machines
	if machines < 3 || n < 20 || n < 2*machines {
		return Plan{}, fmt.Errorf("%d endpoints on %d machines: need at least 3 machines, 20 endpoints and 2 endpoints a machine", n, machines)
	}
	p := Plan{Profile: profile, Endpoints: record.Endpoints(profile), CutMachine: machines}
	on := make([][]string, machines)
	for _, e := range p.Endpoints {
		on[e.Machine-1] = append(on[e.Machine-1], e.Address)
	}
	for i := 0; len(p.spreadOut) < n; i++ {
		for _, m := range on {
			if i < len(m) {
				p.spreadOut = append(p.spreadOut, m[i])
			}
		}
	}
	p.Mailbox, p.Off = p.spreadOut[0], p.spreadOut[1]
	p.Idle = p.spreadOut[2 : 2+profile.WakeSessions]
	p.flow()
	p.wake()
	p.cut()
	p.outage()
	p.catchup()
	p.number()
	return p, nil
}

func (p *Plan) add(phase record.Phase, from, to string, kind record.Kind, at time.Duration) {
	p.Sends = append(p.Sends, Send{Send: record.Send{Phase: phase, From: from, To: to, Kind: kind}, At: at})
}

// spread is the offset of send i of n, evenly laid from first to last.
func spread(i, n int, first, last time.Duration) time.Duration {
	return first + (last-first)*time.Duration(i)/time.Duration(n-1)
}

// flow: the last send leaves 30 s of the 10 minutes for it to arrive.
func (p *Plan) flow() {
	n := len(p.spreadOut)
	all, hot := p.Profile.FlowMails, p.Profile.HotMails
	toMailbox, other := 0, 0
	for i := range all {
		at := spread(i, all, 0, FlowFor-90*time.Second) // the last mail has its wake time left
		if (i+1)*hot/all > i*hot/all {
			from := p.spreadOut[1+toMailbox%fewSenders]
			toMailbox++
			p.add(record.E2E001, from, p.Mailbox, record.Task, at)
			continue
		}
		// Each endpoint in turn sends, one step further on in each round. The
		// mailbox is never the receiver here, so it gets exactly its share.
		from := other % n
		to := (from + 1 + other/n%(n-1)) % n
		if to == 0 {
			to = 1
			if from == 1 {
				to = 2
			}
		}
		other++
		p.add(record.E2E001, p.spreadOut[from], p.spreadOut[to], record.Task, at)
	}
}

// wake: the fyi to a session also waits, in the run, until that session has read
// the task and is idle again.
func (p *Plan) wake() {
	senders := p.spreadOut[2+len(p.Idle):]
	for _, k := range []struct {
		kind  record.Kind
		start time.Duration
	}{{record.Task, 0}, {record.FYI, FYIAt}} {
		for i, to := range p.Idle {
			p.add(record.E2E002, senders[i%len(senders)], to, k.kind, k.start+time.Duration(i)*time.Second)
		}
	}
}

// cut: mail among the machines that stay, and mail from them to the cut one.
func (p *Plan) cut() {
	var up, down []string
	cut := map[string]bool{}
	for _, e := range p.Endpoints {
		cut[e.Address] = e.Machine == p.CutMachine
	}
	for _, a := range p.spreadOut {
		if cut[a] {
			down = append(down, a)
		} else {
			up = append(up, a)
		}
	}
	all := p.Profile.CutMails // half among the others, half to the cut machine
	for i := range all {
		k := i / 2
		to := down[k%len(down)]
		if i%2 == 0 {
			// The next one along in up is often on another machine.
			to = up[(k+1)%len(up)]
		}
		p.add(record.E2E003, up[k%len(up)], to, record.Task, spread(i, all, 10*time.Second, CutFor-10*time.Second))
	}
}

// outage: mail left waiting, then sends that must fail, then new mail.
//
// The waiting mail is fyi, and goes to endpoints that send nothing before the stop: a task would wake its receiver,
// and a send of its own would show it what waits, so either way it would be read before the server is stopped. The
// driver prompts the receivers once the server is back. With few endpoints a receiver gets more than one.
func (p *Plan) outage() {
	n := len(p.spreadOut)
	// The first ones receive, and as many from the second half send: no endpoint does both.
	pairs := min(outageWaiting, n/2)
	i := 0
	for _, part := range []struct {
		count       int
		first, last time.Duration
		refused     bool
	}{
		{outageWaiting, 0, StopAt - 10*time.Second, false},
		{outageRefused, StopAt + 10*time.Second, StopAt + StopFor - 10*time.Second, true},
		{p.Profile.StopMails - outageWaiting, StopAt + StopFor + 10*time.Second, StopAt + StopFor + AfterBy, false},
	} {
		for k := range part.count {
			from, to, kind := p.spreadOut[i%n], p.spreadOut[(i+1)%n], record.Task
			if part.first < StopAt {
				from, to, kind = p.spreadOut[n/2+k%pairs], p.spreadOut[k%pairs], record.FYI
			}
			p.add(record.E2E004, from, to, kind, spread(k, part.count, part.first, part.last))
			p.Sends[len(p.Sends)-1].ExpectRefused = part.refused
			i++
		}
	}
}

func (p *Plan) catchup() {
	all := p.Profile.WaitingMails
	for i := range all {
		p.add(record.E2E005, p.spreadOut[2+i%fewSenders], p.Off, record.Task,
			spread(i, all, 0, OffFor))
	}
}

// number gives each send its mark and its place among its sender's sends to its
// receiver.
func (p *Plan) number() {
	slices.SortStableFunc(p.Sends, func(a, b Send) int {
		if a.Phase != b.Phase {
			if a.Phase < b.Phase {
				return -1
			}
			return 1
		}
		return int(a.At - b.At)
	})
	seq := map[[2]string]int{}
	for i := range p.Sends {
		s := &p.Sends[i]
		s.Mark = record.Mark(i + 1)
		pair := [2]string{s.From, s.To}
		seq[pair]++
		s.Seq = seq[pair]
	}
}
