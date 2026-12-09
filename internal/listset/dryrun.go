package listset

import (
	"errors"
	"slices"
	"sort"

	"github.com/nats-io/jwt/v2"
)

// Stages name where a Refusal came from.
const (
	// StageInForce is a problem with the list set in force, which stops the comparison.
	StageInForce = "in_force"
	// StageValidate is a refusal from Validate on the new list set.
	StageValidate = "validate"
	// StageCheck is a refusal from Check on the new list set's compiled output.
	StageCheck = "check"
	// StageSize is a refusal from SizeCheck.
	StageSize = "size"
)

// Endpoint changes.
const (
	EndpointAdded   = "added"
	EndpointRemoved = "removed"
	EndpointChanged = "changed"
)

// Plan is what applying a new list set would do, computed without signing, pushing, revoking or writing anything
// (REQ-009, AT-008). It is plain data: json.Marshal of equal inputs, given in any order, yields identical bytes. Every
// slice is non-nil (an empty one marshals as []) and sorted by the key named on its field.
//
// When Refused is true the whole list set is refused (REQ-003, REQ-006, REQ-007) and nothing would change: Refusals
// holds every refusal, and all other slices are empty.
type Plan struct {
	// Refused is true when any refusal exists; nothing would change.
	Refused bool `json:"refused"`
	// Refusals holds every refusal from Validate, Check and SizeCheck on the new set, not only the first, sorted by
	// stage (validate, check, size; in_force first), then entry, then reason. If Validate fails, compile cannot run,
	// so only validate refusals are reported.
	Refusals []Refusal `json:"refusals"`
	// Receivers is, per sender and verb, the receivers added and removed, sorted by sender then verb (mail, prompt,
	// status, heartbeat). A sender that is new has everything added; one that leaves has everything removed. The
	// comparison is of effective reach, the addresses each endpoint template would reach (Check's simulation), over
	// the addresses either set names. A pair with no difference is absent.
	Receivers []ReceiverChange `json:"receivers"`
	// Endpoints is the per-endpoint templates added, removed or changed, sorted by sender. Narrowing a sender is a
	// change of its template (REQ-004): no credential is revoked or issued for it.
	Endpoints []EndpointChange `json:"endpoints"`
	// Exceptions is, for a list set with rules, every exception of the new set with the verbs it gains (allow) or
	// loses (deny) for its pair given the rules, sorted by from, to and effect. Absent for a list set without rules and
	// for a refused plan.
	Exceptions []ExceptionImpact `json:"exceptions,omitempty"`
}

// Refusal is one refused entry, with the stage that refused it.
type Refusal struct {
	Stage  string `json:"stage"`
	Entry  string `json:"entry"`
	Reason string `json:"reason"`
}

// ReceiverChange is the receivers one sender gains and loses for one verb. Both lists are sorted.
type ReceiverChange struct {
	Sender  string   `json:"sender"`
	Verb    Verb     `json:"verb"`
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
}

// EndpointChange is one sender's endpoint template that is added, removed or changed.
//
// Applying a changed template on a scoped key disconnects every open connection of that sender (AT-011, ADR 0097);
// the client reconnects and is bound by the new template, with no re-issue needed. Disconnects is true for a changed
// template. An added template has no connections, and a removed one is gone. AddedLines and
// RemovedLines are the permission lines that differ, each written "<pub|sub> <allow|deny> <subject>", sorted; both are
// empty for an added or removed endpoint.
type EndpointChange struct {
	Sender       string   `json:"sender"`
	Change       string   `json:"change"`
	Disconnects  bool     `json:"disconnects"`
	AddedLines   []string `json:"added_lines"`
	RemovedLines []string `json:"removed_lines"`
}

var stageRank = map[string]int{StageInForce: 0, StageValidate: 1, StageCheck: 2, StageSize: 3}

// DryRun compares next with the list set in force and reports what applying it would do (REQ-009). A nil inForce
// means nothing is in force: every sender is new. It is pure: it signs nothing with a real key, does no I/O and does
// not modify its arguments. servers are the limits SizeCheck uses; none means one default server.
//
// It collects every refusal of Validate, Check and SizeCheck on next. If any exists the Plan is Refused and carries
// no changes. A list set in force that does not itself compile is reported as an in_force refusal, because there
// is nothing sound to compare with.
func DryRun(inForce *ListSet, next ListSet, servers []ServerLimits) Plan {
	return DryRunRevoking(inForce, next, servers, 0)
}

// DryRunRevoking is DryRun with the revocation entries of the account JWT in force counted against the size, as the
// run counts them (the target keeps them all).
func DryRunRevoking(inForce *ListSet, next ListSet, servers []ServerLimits, revocations int) Plan {
	return dryRun(inForce, next, servers, revocations, false)
}

// DryRunUnchanged is DryRun for a list set whose compiled content is the content in force: applying it proves the
// generation again and writes no JWT, so no size limit applies. Validate and Check still run.
func DryRunUnchanged(inForce *ListSet, next ListSet) Plan {
	return dryRun(inForce, next, nil, 0, true)
}

func dryRun(inForce *ListSet, next ListSet, servers []ServerLimits, revocations int, skipSize bool) Plan {
	p := Plan{
		Refusals: []Refusal{}, Receivers: []ReceiverChange{}, Endpoints: []EndpointChange{},
	}
	refuse := func(stage string, ps []Problem) {
		for _, q := range ps {
			p.Refusals = append(p.Refusals, Refusal{stage, q.Entry, q.Reason})
		}
	}

	var oldM *model
	var oldC *Compiled
	if inForce != nil {
		m, err := validate(*inForce)
		if err != nil {
			refuse(StageInForce, problemsOf(err))
		} else {
			oldM, oldC = m, build(m)
		}
	}

	newM, err := validate(next)
	var newC *Compiled
	if err != nil {
		refuse(StageValidate, problemsOf(err))
	} else {
		newC = build(newM)
		if err := Check(next, newC); err != nil {
			refuse(StageCheck, problemsOf(err))
		}
		if !skipSize {
			refuse(StageSize, SizeCheck(newC, revocations, servers))
		}
	}

	if len(p.Refusals) == 0 {
		p.Exceptions = newM.exceptionImpacts()
		if err := p.diff(oldM, oldC, newM, newC); err != nil {
			p.Refusals = append(p.Refusals, Refusal{StageCheck, "dry run", err.Error()})
		}
	}
	if len(p.Refusals) > 0 {
		p.Refused = true
		p.Receivers, p.Endpoints = []ReceiverChange{}, []EndpointChange{}
		p.Exceptions = nil
		sort.SliceStable(p.Refusals, func(i, j int) bool {
			a, b := p.Refusals[i], p.Refusals[j]
			if a.Stage != b.Stage {
				return stageRank[a.Stage] < stageRank[b.Stage]
			}
			if a.Entry != b.Entry {
				return a.Entry < b.Entry
			}
			return a.Reason < b.Reason
		})
	}
	return p
}

func problemsOf(err error) []Problem {
	var ve *ValidationError
	var ce *CheckError
	switch {
	case errors.As(err, &ve):
		return ve.Problems
	case errors.As(err, &ce):
		return ce.Problems
	}
	return []Problem{{"list set", err.Error()}}
}

// diff fills the change lists. oldM and oldC are nil when nothing is in force.
func (p *Plan) diff(oldM *model, oldC *Compiled, newM *model, newC *Compiled) error {
	oldEps := map[string]EndpointTemplate{}
	var universe []string
	if oldC != nil {
		for _, e := range oldC.Endpoints {
			oldEps[e.Sender] = e
		}
		universe = universeNamed(oldM)
	}
	newEps := map[string]EndpointTemplate{}
	for _, e := range newC.Endpoints {
		newEps[e.Sender] = e
	}
	universe = append(universe, universeNamed(newM)...)
	slices.Sort(universe)
	universe = slices.Compact(universe)

	senders := map[string]bool{}
	for s := range oldEps {
		senders[s] = true
	}
	for s := range newEps {
		senders[s] = true
	}
	for _, s := range sortedKeys(senders) {
		o, inOld := oldEps[s]
		n, inNew := newEps[s]

		// Receivers, from the effective reach of each endpoint template.
		var before, after map[Verb][]string
		var err error
		if inOld {
			if before, err = reachOver(oldC, s, universe); err != nil {
				return err
			}
		}
		if inNew {
			if after, err = reachOver(newC, s, universe); err != nil {
				return err
			}
		}
		for _, v := range Verbs {
			added := without(after[v], before[v])
			removed := without(before[v], after[v])
			if len(added) > 0 || len(removed) > 0 {
				p.Receivers = append(p.Receivers, ReceiverChange{s, v, added, removed})
			}
		}

		// Endpoint templates and credentials.
		switch {
		case !inNew:
			p.Endpoints = append(p.Endpoints, EndpointChange{Sender: s, Change: EndpointRemoved, AddedLines: []string{}, RemovedLines: []string{}})
		case !inOld:
			p.Endpoints = append(p.Endpoints, EndpointChange{Sender: s, Change: EndpointAdded, AddedLines: []string{}, RemovedLines: []string{}})
		default:
			ol, nl := permLines(o.Permissions), permLines(n.Permissions)
			if added, removed := without(nl, ol), without(ol, nl); len(added) > 0 || len(removed) > 0 {
				p.Endpoints = append(p.Endpoints, EndpointChange{Sender: s, Change: EndpointChanged, Disconnects: true, AddedLines: added, RemovedLines: removed})
			}
		}
	}
	return nil
}

// permLines is the permission lines of p, each "<pub|sub> <allow|deny> <subject>", sorted without repeats: a canonical
// form independent of line order.
func permLines(p jwt.Permissions) []string {
	var out []string
	for _, d := range []struct {
		dir, kind string
		lines     []string
	}{{"pub", "allow", p.Pub.Allow}, {"pub", "deny", p.Pub.Deny}, {"sub", "allow", p.Sub.Allow}, {"sub", "deny", p.Sub.Deny}} {
		for _, l := range d.lines {
			out = append(out, d.dir+" "+d.kind+" "+l)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// without returns the elements of a that are not in b, in order, never nil.
func without(a, b []string) []string {
	out := []string{}
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return slices.Clone(s)
}
