package listset

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// exceptionVerb reports whether an allow or deny entry acts on verb v. Without rules (shape A) an entry acts on every verb.
// Under a policy an exception covers mail and prompt only: status and heartbeat stay open unless a deny rule denies
// them, whatever the exceptions say.
func (m *model) exceptionVerb(v Verb) bool {
	return len(m.rules) == 0 || v == Mail || v == Prompt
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
// alone, with no exception of s taken into account. A deny rule of the group for the pair makes it not open: a deny
// beats an allow.
func (m *model) openBeforeExceptions(s sender, to address, v Verb) bool {
	g := s.addr.groupKey()
	if m.ruleDenying(g, v, to.String()) != nil {
		return false
	}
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
		denied := m.ruleDenying(s.addr.groupKey(), v, to.String()) != nil
		switch {
		case effect == ExceptionAllow && !open && !denied: // a deny rule beats the allow: nothing is gained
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
// returns the notes (a duplicate is ignored; deny wins over an allow of the same pair; an allow whose pair a deny rule
// denies for status or heartbeat) and the deny exceptions kept. denies are the lowered deny rules.
func lowerExceptions(g GroupFile, senders map[string]*SenderLists, denies map[rulePair]map[Verb]bool, bad func(entry, format string, a ...any)) ([]Note, []deniedException) {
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
		entry := exceptionEntry(i, e)
		ok := true
		from, reason := parseAddress(e.From)
		switch {
		case reason != "":
			bad(entry, "from: %s", reason)
			ok = false
		case from.owner != g.Owner:
			bad(entry, "from: owner %q is not the file's owner %q", from.owner, g.Owner)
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
		// REQ-006: a name with no endpoint yet is enforced once it exists; the file is not refused. Nothing is
		// lowered for a sender that does not exist; a receiver that does not exist yet keeps its line.
		for _, a := range []address{from, to} {
			if senders[a.String()] != nil {
				continue
			}
			if !hasGroup(senders, a) {
				notes = append(notes, noGroupEndpointNote(entry, a.groupKey()))
			}
		}
		if senders[from.String()] == nil {
			continue
		}
		k := key{from.String(), to.String(), e.Effect}
		if seen[k] {
			notes = append(notes, Note{LevelInfo, entry, reasonStatedTwice, false})
			continue
		}
		seen[k] = true
		okExc = append(okExc, exc{entry, from, to, e.Effect})
	}

	var kept []deniedException
	for _, e := range okExc {
		if e.effect != ExceptionDeny {
			continue
		}
		s := senders[e.from.String()]
		s.Deny = append(s.Deny, e.to.String())
		kept = append(kept, deniedException{e.entry, e.from, e.to})
	}
	for _, e := range okExc {
		if e.effect != ExceptionAllow {
			continue
		}
		if seen[key{e.from.String(), e.to.String(), ExceptionDeny}] {
			notes = append(notes, Note{LevelInfo, e.entry, reasonDenyWins, false})
			continue
		}
		s := senders[e.from.String()]
		s.Allow = append(s.Allow, e.to.String())
		for _, v := range []Verb{Status, Heartbeat} {
			f := e.from.groupKey()
			if denies[rulePair{f, "*"}][v] || denies[rulePair{f, e.to.groupKey()}][v] {
				notes = append(notes, Note{LevelInfo, e.entry, fmt.Sprintf("deny wins: the deny rule on %s still applies", v), false})
			}
		}
	}
	return notes, kept
}

// denyDetailNotes returns a detail note for each kept deny exception that takes nothing away because neither mail nor
// prompt is open between its pair; a pair a deny rule already denies gets an info note that is not detail-only. m is
// the validated model of the lowered set.
func denyDetailNotes(m *model, denies []deniedException) []Note {
	var out []Note
	for _, d := range denies {
		i := slices.IndexFunc(m.senders, func(s sender) bool { return s.addr == d.from })
		if i < 0 {
			continue
		}
		if len(m.impactOf(m.senders[i], d.to, ExceptionDeny).Loses) == 0 {
			if g := d.from.groupKey(); m.ruleDenying(g, Mail, d.to.String()) != nil && m.ruleDenying(g, Prompt, d.to.String()) != nil {
				out = append(out, Note{LevelInfo, d.entry, reasonRuleDenied, false})
				continue
			}
			out = append(out, Note{LevelInfo, d.entry, reasonDenyNothing, true})
		}
	}
	return out
}

// hasGroup reports whether any endpoint of a's owner and group exists.
func hasGroup(senders map[string]*SenderLists, a address) bool {
	for _, s := range senders {
		if b, _ := parseAddress(s.Sender); b.groupKey() == a.groupKey() {
			return true
		}
	}
	return false
}
