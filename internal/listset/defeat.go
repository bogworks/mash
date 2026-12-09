package listset

import (
	"fmt"
	"strings"
)

// denyRuleOf is a deny rule of a file, for the warning of an allow it defeats.
type denyRuleOf struct {
	entry    string
	num      string // "rule 3": the rule without its groups
	from, to string // bare group names, or "*"
	verbs    []Verb
}

// pairOverlaps reports whether two group names (bare, or "*" for every group) can name the same group.
func pairOverlaps(a, b string) bool { return a == "*" || b == "*" || a == b }

// defeatedAllowNotes warns about an allow that a deny defeats (OP-24): an allow rule, or an allow exception for mail or
// prompt, whose pair a deny rule of the same verb also covers. A deny beats an allow, so the allow changes nothing for
// that pair. It is a warning, never a refusal, and it names the deny rule. g must be a file Lower accepted.
func defeatedAllowNotes(g GroupFile) []Note {
	var denies []denyRuleOf
	for i, r := range g.Rules {
		if r.Effect != Deny {
			continue
		}
		from, r1 := bareGroup(g.Owner, r.From)
		to, r2 := bareGroup(g.Owner, r.To)
		if r1 != "" || r2 != "" {
			continue
		}
		denies = append(denies, denyRuleOf{ruleEntry(i, r), fmt.Sprintf("rule %d", i+1), from, to, r.Verbs})
	}
	if len(denies) == 0 {
		return nil
	}
	hasVerb := func(vs []Verb, v Verb) bool {
		for _, x := range vs {
			if x == v {
				return true
			}
		}
		return false
	}
	var notes []Note
	for i, r := range g.Rules {
		if r.Effect != "" && r.Effect != Allow {
			continue
		}
		from, r1 := bareGroup(g.Owner, r.From)
		to, r2 := bareGroup(g.Owner, r.To)
		if r1 != "" || r2 != "" {
			continue
		}
		for _, d := range denies {
			if !pairOverlaps(from, d.from) || !pairOverlaps(to, d.to) {
				continue
			}
			var hit []string
			for _, v := range Verbs {
				if hasVerb(r.Verbs, v) && hasVerb(d.verbs, v) {
					hit = append(hit, string(v))
				}
			}
			if len(hit) > 0 {
				notes = append(notes, Note{LevelWarning, ruleEntry(i, r), fmt.Sprintf("%s denied by %s", strings.Join(hit, ", "), d.num), false})
			}
		}
	}
	denyExc := map[[2]string]bool{}
	for _, e := range g.Exceptions {
		if e.Effect == ExceptionDeny {
			denyExc[[2]string{e.From, e.To}] = true
		}
	}
	for i, e := range g.Exceptions {
		if e.Effect != ExceptionAllow || denyExc[[2]string{e.From, e.To}] {
			continue // an allow beside a deny exception of its pair is already a note of its own
		}
		from, r1 := parseAddress(e.From)
		to, r2 := parseAddress(e.To)
		if r1 != "" || r2 != "" {
			continue
		}
		for _, d := range denies {
			if !pairOverlaps(from.group, d.from) || !pairOverlaps(to.group, d.to) {
				continue
			}
			var hit []string
			for _, v := range []Verb{Mail, Prompt} {
				if hasVerb(d.verbs, v) {
					hit = append(hit, string(v))
				}
			}
			if len(hit) > 0 {
				// an exception covers mail and prompt: name the verb when the deny takes only one of them
				// (short: "no mail: rule 3" keeps the headline under 80 columns)
				by := "denied by " + d.num
				if len(hit) == 1 {
					by = "no " + hit[0] + ": " + d.num
				}
				notes = append(notes, Note{LevelWarning, exceptionEntry(i, e), by, false})
			}
		}
	}
	return notes
}
