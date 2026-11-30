package listset

import (
	"fmt"
	"sort"
	"strings"
)

// ExceptionImpact is what one exception does to its pair, verb by verb, given the rules. An allow exception gains the
// verbs that are not already open between the pair; a deny exception loses the verbs that were open. A tag carries no
// verb, so an exception acts on all four, and the lists say which of them it really changes: a verb already open is not
// gained, and a verb that was closed is not lost.
type ExceptionImpact struct {
	// From and To are the exception's three-part addresses.
	From string `json:"from"`
	To   string `json:"to"`
	// Effect is "allow" or "deny".
	Effect ExceptionEffect `json:"effect"`
	// Gains is the verbs an allow adds for the pair, in Verbs order; empty for a deny. Never nil.
	Gains []Verb `json:"gains"`
	// Loses is the verbs a deny takes away for the pair, in Verbs order; empty for an allow. Never nil.
	Loses []Verb `json:"loses"`
	// Detail is one plain sentence, for example "acme.ops.alice to acme.dev.erin: allow gains mail, prompt, status,
	// heartbeat".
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
	for _, v := range Verbs {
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
