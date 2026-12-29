// Package plan is the scale run's sending plan: every send of the mail phases,
// fixed before the run starts. The same numbers of endpoints and machines give
// the same plan.
package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"time"
)

// Phase names the scenario a send belongs to. E2E-006 and E2E-007 send nothing
// of their own.
type Phase string

const (
	Flow     Phase = "E2E-001" // mail among all endpoints
	Wake     Phase = "E2E-002" // idle sessions get a task, later an fyi
	Cut      Phase = "E2E-003" // one machine's network is cut
	Outage   Phase = "E2E-004" // the server is stopped
	Catchup  Phase = "E2E-005" // one endpoint is off while mail waits for it
	KindTask       = "task"
	KindFYI        = "fyi"
)

// The times of the faults, which the offsets of the sends are laid around.
const (
	CutFor  = 3 * time.Minute  // Cut: the network is cut from offset 0 for this long
	StopAt  = 30 * time.Second // Outage: the server is stopped at this offset
	StopFor = 3 * time.Minute  // and started again this much later
)

// The mail counts. They do not change with the number of endpoints.
const (
	flowMails      = 2000
	mailboxMails   = 150
	idleSessions   = 10
	cutAmongOthers = 40
	cutToCut       = 40
	outageWaiting  = 20
	outageRefused  = 10
	outageAfter    = 30
	catchupMails   = 300

	groups = 3
	// fewSenders send the mail whose order shows: each sends many to one receiver.
	fewSenders = 10
)

// Endpoint is one mailbox of the run and the machine it runs on, from 1.
type Endpoint struct {
	Name    string
	Machine int
}

// Send is one planned send.
type Send struct {
	Phase    Phase
	From, To string
	Mark     string        // unique in the plan
	Seq      int           // from 1, per From and To over the whole plan, refused sends included
	Kind     string        // KindTask or KindFYI; no send is urgent
	At       time.Duration // earliest time of the send, from the start of its phase
	Accepted bool          // false: the send is expected to fail
}

// Plan is the whole run's mail.
type Plan struct {
	Endpoints  []Endpoint
	Mailbox    string   // gets many of Flow's mails
	Off        string   // is off during Catchup until every send of it is accepted
	Idle       []string // are idle in Wake
	CutMachine int      // loses its network in Cut
	Sends      []Send   // by phase, then by At
}

// Body is the whole text of the mail with this mark. It is one line, so that it
// reads the same when it is shown quoted.
func Body(mark string) string {
	return "Scale test mail " + mark + ". Nothing to do."
}

// BodyHash is the SHA-256, in hex, of Body(mark).
func BodyHash(mark string) string {
	sum := sha256.Sum256([]byte(Body(mark)))
	return hex.EncodeToString(sum[:])
}

// New makes the plan for this many endpoints on this many machines.
func New(endpoints, machines int) (Plan, error) {
	// Three machines, so that two can still mail each other when one is cut.
	if machines < 3 || endpoints < 20 || endpoints < 2*machines {
		return Plan{}, fmt.Errorf("%d endpoints on %d machines: need at least 3 machines, 20 endpoints and 2 endpoints a machine", endpoints, machines)
	}
	p := Plan{CutMachine: machines}
	for i := range endpoints {
		p.Endpoints = append(p.Endpoints, Endpoint{
			Name:    fmt.Sprintf("alice.g%d.n%03d", i*groups/endpoints+1, i+1),
			Machine: i%machines + 1,
		})
	}
	name := func(i int) string { return p.Endpoints[i].Name }
	p.Mailbox, p.Off = name(0), name(1)
	for i := range idleSessions {
		p.Idle = append(p.Idle, name(2+i))
	}
	p.flow()
	p.wake()
	p.cut()
	p.outage()
	p.catchup()
	p.number()
	return p, nil
}

func (p *Plan) add(phase Phase, from, to, kind string, at time.Duration, accepted bool) {
	p.Sends = append(p.Sends, Send{Phase: phase, From: from, To: to, Kind: kind, At: at, Accepted: accepted})
}

// spread is the offset of send i of n, evenly laid from first to last.
func spread(i, n int, first, last time.Duration) time.Duration {
	return first + (last-first)*time.Duration(i)/time.Duration(n-1)
}

// flow: the last send leaves 30 s of the 10 minutes for it to arrive.
func (p *Plan) flow() {
	n := len(p.Endpoints)
	toMailbox, other := 0, 0
	for i := range flowMails {
		at := spread(i, flowMails, 0, 10*time.Minute-30*time.Second)
		if (i+1)*mailboxMails/flowMails > i*mailboxMails/flowMails {
			from := p.Endpoints[1+toMailbox%fewSenders].Name
			toMailbox++
			p.add(Flow, from, p.Mailbox, KindTask, at, true)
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
		p.add(Flow, p.Endpoints[from].Name, p.Endpoints[to].Name, KindTask, at, true)
	}
}

// wake: the fyi to a session also waits, in the run, until that session has read
// the task and is idle again.
func (p *Plan) wake() {
	senders := p.Endpoints[2+idleSessions:]
	for _, k := range []struct {
		kind  string
		start time.Duration
	}{{KindTask, 0}, {KindFYI, 90 * time.Second}} {
		for i, to := range p.Idle {
			p.add(Wake, senders[i%len(senders)].Name, to, k.kind, k.start+time.Duration(i)*time.Second, true)
		}
	}
}

// cut: mail among the machines that stay, and mail from them to the cut one.
func (p *Plan) cut() {
	var up, down []string
	for _, e := range p.Endpoints {
		if e.Machine == p.CutMachine {
			down = append(down, e.Name)
		} else {
			up = append(up, e.Name)
		}
	}
	const all = cutAmongOthers + cutToCut
	for i := range all {
		k := i / 2
		to := down[k%len(down)]
		if i%2 == 0 {
			// The next one along in up is often on another machine.
			to = up[(k+1)%len(up)]
		}
		p.add(Cut, up[k%len(up)], to, KindTask, spread(i, all, 10*time.Second, CutFor-10*time.Second), true)
	}
}

// outage: mail left waiting, then sends that must fail, then new mail.
func (p *Plan) outage() {
	n := len(p.Endpoints)
	i := 0
	for _, part := range []struct {
		count       int
		first, last time.Duration
		accepted    bool
	}{
		{outageWaiting, 0, StopAt - 10*time.Second, true},
		{outageRefused, StopAt + 10*time.Second, StopAt + StopFor - 10*time.Second, false},
		{outageAfter, StopAt + StopFor + 10*time.Second, StopAt + StopFor + 70*time.Second, true},
	} {
		for k := range part.count {
			p.add(Outage, p.Endpoints[i%n].Name, p.Endpoints[(i+1)%n].Name, KindTask,
				spread(k, part.count, part.first, part.last), part.accepted)
			i++
		}
	}
}

func (p *Plan) catchup() {
	for i := range catchupMails {
		p.add(Catchup, p.Endpoints[2+i%fewSenders].Name, p.Off, KindTask,
			spread(i, catchupMails, 0, 2*time.Minute), true)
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
		s.Mark = fmt.Sprintf("scale-%05d", i+1)
		pair := [2]string{s.From, s.To}
		seq[pair]++
		s.Seq = seq[pair]
	}
}
