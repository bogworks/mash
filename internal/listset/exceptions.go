package listset

import (
	"fmt"
	"slices"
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

// deniedException is a deny exception that Lower kept, for the detail note on a deny that changes nothing.
type deniedException struct {
	entry    string
	from, to address
}

// lowerExceptions turns the exceptions of a group file into the Allow and Deny lists of senders. Problems go to bad. It
// returns the notes (a duplicate is ignored; deny wins over an allow of the same pair; an allow whose pair a close rule
// closes for status or heartbeat) and the deny exceptions kept. closes are the lowered close rules.
func lowerExceptions(g GroupFile, senders map[string]*SenderLists, closes map[rulePair]map[Verb]bool, bad func(entry, format string, a ...any)) ([]Note, []deniedException) {
	type exc struct {
		entry    string
		from, to address
		effect   ExceptionEffect
	}
	type key struct {
		from, to string
		effect   ExceptionEffect
	}
	var notes []Note
	var okExc []exc
	seen := map[key]bool{}
	for i, e := range g.Exceptions {
		entry := fmt.Sprintf("exception %d (%s to %s)", i+1, quote(e.From), quote(e.To))
		ok := true
		from, reason := parseAddress(e.From)
		switch {
		case reason != "":
			bad(entry, "from: %s", reason)
			ok = false
		case from.owner != g.Owner:
			bad(entry, "from: owner %q is not the file's owner %q", from.owner, g.Owner)
			ok = false
		case senders[from.String()] == nil:
			bad(entry, "from: %s is not an endpoint of the owner", from)
			ok = false
		}
		to, reason := parseAddress(e.To)
		switch {
		case reason != "":
			bad(entry, "to: %s", reason)
			ok = false
		case to.owner != g.Owner:
			bad(entry, "to: owner %q is not the file's owner %q", to.owner, g.Owner)
			ok = false
		}
		if e.Effect != ExceptionAllow && e.Effect != ExceptionDeny {
			bad(entry, "effect %q: use allow or deny (it is required)", string(e.Effect))
			ok = false
		}
		if !ok {
			continue
		}
		k := key{from.String(), to.String(), e.Effect}
		if seen[k] {
			notes = append(notes, Note{LevelNote, entry, reasonStatedTwice, false})
			continue
		}
		seen[k] = true
		okExc = append(okExc, exc{entry, from, to, e.Effect})
	}

	var denies []deniedException
	for _, e := range okExc {
		if e.effect != ExceptionDeny {
			continue
		}
		s := senders[e.from.String()]
		s.Deny = append(s.Deny, e.to.String())
		denies = append(denies, deniedException{e.entry, e.from, e.to})
	}
	for _, e := range okExc {
		if e.effect != ExceptionAllow {
			continue
		}
		if seen[key{e.from.String(), e.to.String(), ExceptionDeny}] {
			notes = append(notes, Note{LevelNote, e.entry, reasonDenyWins, false})
			continue
		}
		s := senders[e.from.String()]
		s.Allow = append(s.Allow, e.to.String())
		for _, v := range []Verb{Status, Heartbeat} {
			f := e.from.groupKey()
			if closes[rulePair{f, "*"}][v] || closes[rulePair{f, e.to.groupKey()}][v] {
				notes = append(notes, Note{LevelNote, e.entry, fmt.Sprintf("close wins: the close rule on %s still applies", v), false})
			}
		}
	}
	return notes, denies
}

// denyDetailNotes returns a detail note for each kept deny exception that takes nothing away because neither mail nor
// prompt is open between its pair. m is the validated model of the lowered set.
func denyDetailNotes(m *model, denies []deniedException) []Note {
	var out []Note
	for _, d := range denies {
		i := slices.IndexFunc(m.senders, func(s sender) bool { return s.addr == d.from })
		if i < 0 {
			continue
		}
		if len(m.impactOf(m.senders[i], d.to, ExceptionDeny).Loses) == 0 {
			out = append(out, Note{LevelNote, d.entry, reasonDenyNothing, true})
		}
	}
	return out
}
