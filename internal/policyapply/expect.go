package policyapply

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/listset"
)

// RemovedReach is one (sender, verb, receiver) the previous generation's template reached and the target's does not.
type RemovedReach struct {
	Sender   string
	Verb     listset.Verb
	Receiver string
	Op       Op
	Subject  string
	// Probe is the sender's credential: its name only, signed by the endpoint's own scoped key. Under the target
	// template that key no longer grants the reach (REQ-004: narrowing is a template change; no credential changes).
	Probe ProbeCred
}

// Expect is what the gate checks for a target generation: reach, per server. There is no revocation to check: a
// policy change writes none (REQ-004).
type Expect struct {
	// Removed are the reaches the change takes away for endpoints present in both generations: the gate probes each
	// on every server with a credential signed by the endpoint's own scoped key. Sorted by sender, verb and receiver.
	Removed []RemovedReach
	// RemovedSenders are the senders of the previous generation the target does not have, sorted. Each needs a closed
	// witness on every server: a connection it opened before the push must not stay usable (its scoped key left the
	// account JWT).
	RemovedSenders []string
}

// NewExpect derives what the gate checks, purely from the previous generation's Compiled (nil when none) and the
// target's. The universe is every sender of either generation and every address a template of either names literally. A sender only in one of them has no removed reach: a
// removed sender is covered by a required closed witness (RemovedSenders).
func NewExpect(prev, target *listset.Compiled) (Expect, error) {
	var e Expect
	if prev == nil || target == nil {
		return e, nil
	}
	universe := map[string]bool{}
	oldSenders := map[string]bool{}
	newEndpoints := map[string]listset.EndpointTemplate{}
	for _, t := range prev.Endpoints {
		universe[t.Sender] = true
		oldSenders[t.Sender] = true
		addNamed(universe, t.Permissions)
	}
	for _, t := range target.Endpoints {
		universe[t.Sender] = true
		newEndpoints[t.Sender] = t
		addNamed(universe, t.Permissions)
	}
	for s := range oldSenders {
		if _, ok := newEndpoints[s]; !ok {
			e.RemovedSenders = append(e.RemovedSenders, s)
		}
	}
	sort.Strings(e.RemovedSenders)
	all := make([]string, 0, len(universe))
	for a := range universe {
		all = append(all, a)
	}
	sort.Strings(all)
	for _, s := range all {
		nt, ok := newEndpoints[s]
		if !ok || !oldSenders[s] {
			continue
		}
		before, err := listset.ReachOf(prev, s, all)
		if err != nil {
			return Expect{}, fmt.Errorf("previous generation: %w", err)
		}
		after, err := listset.ReachOf(target, s, all)
		if err != nil {
			return Expect{}, fmt.Errorf("target generation: %w", err)
		}
		for _, v := range listset.Verbs {
			for _, r := range before[v] {
				if slices.Contains(after[v], r) {
					continue
				}
				e.Removed = append(e.Removed, RemovedReach{
					Sender: s, Verb: v, Receiver: r, Op: OpOf(v), Subject: listset.Subject(v, r),
					Probe: ProbeCred{Sender: s, Name: nt.Name},
				})
			}
		}
	}
	return e, nil
}

// addNamed adds to universe each address a template names literally on a mail, prompt, status or heartbeat subject, so
// a receiver that is not a sender (an allow of an address outside the list set's senders) is still a reach that can be
// removed and probed. Wildcard lines name no single address.
func addNamed(universe map[string]bool, p jwt.Permissions) {
	for _, lines := range [][]string{p.Pub.Allow, p.Pub.Deny, p.Sub.Allow, p.Sub.Deny} {
		for _, l := range lines {
			for _, v := range listset.Verbs {
				prefix := listset.Subject(v, "")
				if a, ok := strings.CutPrefix(l, prefix); ok && a != "" && !strings.ContainsAny(a, "*>") {
					universe[a] = true
				}
			}
		}
	}
}
