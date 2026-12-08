// Package listset turns a list set into one scoped-key permission template per sender, and refuses to produce
// anything the NATS server would not enforce exactly as the lists say.
//
// The contract is mash-messaging-policy draft-2 (REQ-001 to REQ-006, AT-002, AT-004; ADR 0102). A list set is, for one
// NATS account (one owner), a shared or closed switch per group and verb, and per sending address an allow list
// and a deny list of exact three-part addresses. This package has no file format yet: ListSet is the
// shape a decoded list set would have, so that bad shapes can be refused. Group-to-group rules (shape C, GroupFile) are
// a front end: Lower turns a group file into a ListSet whose Rules hold the group rules, and everything below works on
// the ListSet.
//
// Validate is pure. Compile validates, builds, and then runs Check on its own output; Check simulates every sender's
// template the way nats-server enforces it and compares what the server would allow with what the lists
// give. Nothing is returned on any error.
package listset

import (
	"fmt"
	"strings"
)

// Verb is one kind of traffic. Mail, prompt and status are publish verbs; heartbeat is a subscribe verb (a sender
// watches the heartbeats it is allowed, and publishes only its own).
type Verb string

// The four verbs. Every group with a sender states a switch for each of them.
const (
	Mail      Verb = "mail"
	Prompt    Verb = "prompt"
	Status    Verb = "status"
	Heartbeat Verb = "heartbeat"
)

// Verbs lists the four verbs in the order the package reports them.
var Verbs = []Verb{Mail, Prompt, Status, Heartbeat}

// subject is the subject word of v: agents.<subject>.<owner>.<group>.<instance>. Heartbeat is "hb" (SAP).
func (v Verb) subject() string {
	if v == Heartbeat {
		return "hb"
	}
	return string(v)
}

func (v Verb) valid() bool {
	for _, x := range Verbs {
		if v == x {
			return true
		}
	}
	return false
}

// Switch is the setting of one group for one verb. Shared turns the owner line on: every sender of the group
// reaches every address of the group. Closed leaves a sender only the addresses on its allow list.
type Switch string

// The two switch values.
const (
	Shared Switch = "shared"
	Closed Switch = "closed"
)

// ListSet is the switches and lists for one account.
type ListSet struct {
	// Owner is the account's owner part. Every address and group must carry it.
	Owner string
	// Base is the generation the writer based this list set on: the one in force when it was written, 0 when
	// nothing was in force. Accept refuses a list set whose Base is not the generation in force (REQ-017).
	Base uint64
	// Switches holds the group-wide switches. A sender's group must state all four verbs, each once.
	Switches []SwitchEntry
	// Senders holds one entry per sending address. A sender with empty lists is still listed: it gets a credential
	// that reaches only what its group's shared verbs give.
	Senders []SenderLists
	// Rules holds the group-to-group rules of shape C (see Lower). A rule lets every sender of its From group reach
	// every address of its To group with its verbs, through literal lines in the From group's template. Empty for a
	// list set written in shape A.
	Rules []GroupRule
}

// RuleEffect is what a group rule does: allow it, or deny it.
type RuleEffect string

// The two rule effects. The empty value means Allow. Deny is legal for all four verbs. A deny rule becomes deny lines on
// the template of every endpoint of its From group (see ruleDenyLines), and a deny line beats any allow line.
const (
	Allow RuleEffect = "allow"
	Deny  RuleEffect = "deny"
)

// GroupRule lets the senders of group From reach the addresses of group To with Verbs. From is "owner.group". To is
// "owner.group", or "*" for every group of the owner; "*" is legal nowhere else.
//
// For heartbeat, From is the observer and To the endpoint seen: the rule puts a subscribe line on From's template,
// agents.hb.<owner>.<to group>.* (agents.hb.<owner>.*.* for a To of "*"). The endpoint's own heartbeat publish is a
// fixed line and needs no rule. A rule's From is always one exact group here; Lower writes a file rule from "*" out
// once per group that has an endpoint.
type GroupRule struct {
	From   string
	To     string
	Verbs  []Verb
	Effect RuleEffect
}

// SwitchEntry sets one verb for one group. Group is "owner.group". A three-part address in Group is a switch
// for a single sender, which is refused.
type SwitchEntry struct {
	Group  string
	Verb   Verb
	Switch Switch
}

// SenderLists are the exceptions of one sending address, all three-part addresses "owner.group.instance".
//
// Allow names the addresses reachable beyond the owner line. Deny names addresses of the sender's own group
// taken away from a shared verb; it is refused when the group has no shared verb, when the target is outside the
// sender's group, or when the same address is also allowed. An empty list means nobody, never everyone.
type SenderLists struct {
	Sender string
	Allow  []string
	Deny   []string
}

// Problem is one refused entry and the reason.
type Problem struct {
	// Entry names the entry, for example `allow of "foo.c.core": "foo.c.*"`.
	Entry  string
	Reason string
}

func (p Problem) String() string { return p.Entry + ": " + p.Reason }

func joinProblems(ps []Problem) string {
	var b strings.Builder
	for i, p := range ps {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(p.String())
	}
	return b.String()
}

// ValidationError is the error Validate and Compile return for a list set that is refused. It lists every bad entry.
type ValidationError struct{ Problems []Problem }

func (e *ValidationError) Error() string {
	return fmt.Sprintf("list set refused, %d problem(s): %s", len(e.Problems), joinProblems(e.Problems))
}

// CheckError is the error Check (and so Compile) returns when compiled output would not enforce the lists exactly.
// Each problem names the sender and the verb where it applies.
type CheckError struct{ Problems []Problem }

func (e *CheckError) Error() string {
	return fmt.Sprintf("compiled policy refused, %d problem(s): %s", len(e.Problems), joinProblems(e.Problems))
}
