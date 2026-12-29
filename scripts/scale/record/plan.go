// Package record holds what the parts of the scale test share: the run profile, the planned sends, the ledger of what
// happened (one JSON object per line) and the record file of one run. It judges nothing, plans nothing and starts
// nothing.
//
// No type here has a field for a seed, the text of a credentials file or a token, and nothing of that kind may be put
// into a free-text field (Attempt.Error, Check.Detail, Measurement.Value).
package record

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
)

// Phase names one scenario of the run. It is also the id of the scenario's check in the record file.
type Phase string

// The phases, in the order of the run.
const (
	E2E001 Phase = "E2E-001" // all endpoints come up and the flow mail is sent
	E2E002 Phase = "E2E-002" // idle sessions are woken by a task mail and not by an fyi
	E2E003 Phase = "E2E-003" // one machine's network is cut and restored
	E2E004 Phase = "E2E-004" // the server is stopped and started
	E2E005 Phase = "E2E-005" // one endpoint is off while mail is sent to it
	E2E006 Phase = "E2E-006" // mash who at four fixed moments; no mail of its own
)

// Phases returns the six phases in order.
func Phases() []Phase { return []Phase{E2E001, E2E002, E2E003, E2E004, E2E005, E2E006} }

// Profile is the size of a run. Profiles compare with ==.
type Profile struct {
	Endpoints    int `json:"endpoints"`
	Machines     int `json:"machines"`      // machines that hold endpoints; the server's is not counted
	FlowMails    int `json:"flow_mails"`    // E2E-001
	HotMails     int `json:"hot_mails"`     // those of FlowMails that go to one mailbox
	WakeSessions int `json:"wake_sessions"` // E2E-002: each gets one task mail, then one fyi
	CutMails     int `json:"cut_mails"`     // E2E-003
	StopMails    int `json:"stop_mails"`    // E2E-004: accepted sends; a send that the stopped server refuses is extra
	WaitingMails int `json:"waiting_mails"` // E2E-005: all to the endpoint that is off
}

// Standard is the profile of a release candidate: the only one a release check accepts. A run of another size changes
// Endpoints and Machines on a copy.
func Standard() Profile {
	return Profile{Endpoints: 100, Machines: 3, FlowMails: 2000, HotMails: 150, WakeSessions: 10,
		CutMails: 80, StopMails: 50, WaitingMails: 300}
}

// Mails is the number of mails the plan holds for a phase.
func (p Profile) Mails(ph Phase) int {
	switch ph {
	case E2E001:
		return p.FlowMails
	case E2E002:
		return 2 * p.WakeSessions
	case E2E003:
		return p.CutMails
	case E2E004:
		return p.StopMails
	case E2E005:
		return p.WaitingMails
	}
	return 0
}

// TotalMails is the number of mails the plan holds.
func (p Profile) TotalMails() int {
	n := 0
	for _, ph := range Phases() {
		n += p.Mails(ph)
	}
	return n
}

// Validate reports a profile that no run can have.
func (p Profile) Validate() error {
	switch {
	case p.Machines < 1 || p.Endpoints < p.Machines:
		return errors.New("profile: need at least one machine and one endpoint on each")
	case p.FlowMails < 0 || p.HotMails < 0 || p.WakeSessions < 0 || p.CutMails < 0 || p.StopMails < 0 || p.WaitingMails < 0:
		return errors.New("profile: a count is negative")
	case p.HotMails > p.FlowMails:
		return errors.New("profile: more hot mails than flow mails")
	case p.WakeSessions > p.Endpoints:
		return errors.New("profile: more wake sessions than endpoints")
	}
	return nil
}

// Endpoint is one endpoint of a run and the machine it runs on.
type Endpoint struct {
	Address string
	Machine int // 1 to Profile.Machines
}

// Endpoints lists the endpoints of a profile: alice.g1.n001, alice.g2.n002, alice.g3.n003, alice.g1.n004 and so on.
// They fill the machines in blocks of equal size, the first machines taking one more each when it does not divide
// (100 on 3: 34, 33, 33). The profile must be valid.
func Endpoints(p Profile) []Endpoint {
	out := make([]Endpoint, 0, p.Endpoints)
	for m := 1; m <= p.Machines; m++ {
		size := p.Endpoints / p.Machines
		if m <= p.Endpoints%p.Machines {
			size++
		}
		for range size {
			i := len(out)
			out = append(out, Endpoint{Address: fmt.Sprintf("alice.g%d.n%03d", i%3+1, i+1), Machine: m})
		}
	}
	return out
}

// Kind is the kind of a planned mail.
type Kind string

// The kinds the plan uses.
const (
	Task Kind = "task"
	FYI  Kind = "fyi"
)

// Send is one planned send.
type Send struct {
	Mark  string `json:"mark"` // unique in the run; see Mark
	From  string `json:"from"`
	To    string `json:"to"`
	Phase Phase  `json:"phase"`
	Kind  Kind   `json:"kind"`
	Seq   int    `json:"seq"` // 1, 2, 3... for each From to each To, across all phases, in the order of sending
	// ExpectRefused marks a send made while the server is stopped: it must not be accepted. It takes a Seq, so a
	// receiver's numbers have gaps: it never arrives if it was refused, and may arrive once if its outcome is unknown.
	ExpectRefused bool `json:"expect_refused,omitempty"`
}

var markRE = regexp.MustCompile(`scalemark-[0-9]{6,}`)

// Mark is the mark of the n-th planned send, n from 1. The plan writes it into the body.
func Mark(n int) string { return fmt.Sprintf("scalemark-%06d", n) }

// FindMark returns the first mark in a body, or "" if it holds none.
func FindMark(body string) string { return markRE.FindString(body) }

// BodySHA256 is the hash of a body in the ledger: of the exact text given to send. A receiver hashes what it was shown
// after taking off what mash added to it (the "> " before each line). A body with no newline at its end keeps the two
// sides simple.
func BodySHA256(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}
