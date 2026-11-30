package listset

import (
	"fmt"
	"sort"
	"strings"
)

// exceptionVerb reports whether an allow or deny tag acts on verb v. Without rules (shape A) a tag acts on every verb.
// Under a policy an exception covers mail and prompt only: status and heartbeat stay open unless a close rule closes
// them, whatever the exceptions say.
func (m *model) exceptionVerb(v Verb) bool {
	return len(m.rules) == 0 || v == Mail || v == Prompt
}

// exceptionLines are the template lines of the allow and deny tags for verb v on group g's key: the allow line (a publish
// line, or the subscribe line for heartbeat) and the deny line, which exists only on a deny key (withDeny) and only for a
// verb the group shares or a rule allows (a deny beats an allow, and a closed verb has no line to take an address from).
// Under a policy neither exists for status or heartbeat. All exception lines of the template come from here, so exceptions
// can be removed without touching the rule lines.
func exceptionLines(m *model, owner, g string, v Verb, withDeny bool) (allow, deny []string) {
	if !m.exceptionVerb(v) {
		return nil, nil
	}
	allow = []string{"agents." + v.subject() + "." + owner + "." + allowT}
	if withDeny && (m.shared(g, v) || len(m.ruleAllows(g, v)) > 0) {
		deny = []string{"agents." + v.subject() + "." + owner + "." + denyT}
	}
	return allow, deny
}

// ExceptionImpact is what one exception does to its pair, verb by verb, given the rules. An allow exception gains the
// verbs that are not already open between the pair; a deny exception loses the verbs that were open. An exception covers
// mail and prompt only, and the lists say which of those it really changes: a verb already open is not gained, and a
// verb that was closed is not lost. Status and heartbeat are never gained or lost by an exception.
type ExceptionImpact struct {
	// From and To are the exception's three-part addresses.
	From string `json:"from"`
	To   string `json:"to"`
	// Effect is "allow" or "deny".
	Effect ExceptionEffect `json:"effect"`
	// Gains is the verbs (mail, prompt) an allow adds for the pair, in Verbs order; empty for a deny. Never nil.
	Gains []Verb `json:"gains"`
	// Loses is the verbs (mail, prompt) a deny takes away for the pair, in Verbs order; empty for an allow. Never nil.
	Loses []Verb `json:"loses"`
	// Detail is one plain sentence, for example "acme.ops.alice to acme.dev.erin: allow gains mail, prompt".
	Detail string `json:"detail"`
}

// openBeforeExceptions reports whether verb v is open from sender s to address to by the group's switches and rules
// alone, with no exception of s taken into account.
func (m *model) openBeforeExceptions(s sender, to address, v Verb) bool {
	g := s.addr.groupKey()
	if to.groupKey() == g && m.shared(g, v) {
		return true
	}
	for _, r := range m.ruleAllows(g, v) {
		if r.covers(m.owner, to.String()) {
			return true
		}
	}
	return false
}

// impactOf describes the exception of sender s naming to, as an allow or a deny.
func (m *model) impactOf(s sender, to address, effect ExceptionEffect) ExceptionImpact {
	im := ExceptionImpact{From: s.addr.String(), To: to.String(), Effect: effect, Gains: []Verb{}, Loses: []Verb{}}
	for _, v := range []Verb{Mail, Prompt} {
		open := m.openBeforeExceptions(s, to, v)
		switch {
		case effect == ExceptionAllow && !open:
			im.Gains = append(im.Gains, v)
		case effect == ExceptionDeny && open:
			im.Loses = append(im.Loses, v)
		}
	}
	verb, list := "gains", im.Gains
	if effect == ExceptionDeny {
		verb, list = "loses", im.Loses
	}
	what := "nothing"
	if len(list) > 0 {
		names := make([]string, len(list))
		for i, v := range list {
			names[i] = string(v)
		}
		what = strings.Join(names, ", ")
	}
	im.Detail = fmt.Sprintf("%s to %s: %s %s %s", im.From, im.To, effect, verb, what)
	return im
}

// exceptionImpacts lists the impact of every exception (allow and deny entry) of a policy, sorted by from, to and
// effect. It is nil for a list set without rules.
func (m *model) exceptionImpacts() []ExceptionImpact {
	if len(m.rules) == 0 {
		return nil
	}
	out := []ExceptionImpact{}
	for _, s := range m.senders {
		for _, a := range s.allow {
			out = append(out, m.impactOf(s, a, ExceptionAllow))
		}
		for _, d := range s.deny {
			out = append(out, m.impactOf(s, d, ExceptionDeny))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.From != b.From {
			return a.From < b.From
		}
		if a.To != b.To {
			return a.To < b.To
		}
		return a.Effect < b.Effect
	})
	return out
}
