package listset

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/bogworks/mash/internal/sap"
)

// address is a parsed three-part address, "owner.group.instance", with the account's owner as its first part.
type address struct{ owner, group, instance string }

func (a address) String() string { return a.owner + "." + a.group + "." + a.instance }

// groupKey is "owner.group".
func (a address) groupKey() string { return a.owner + "." + a.group }

// tail is "group.instance", the tag value form of an address inside the account's owner.
func (a address) tail() string { return a.group + "." + a.instance }

// parseAddress parses a three-part address with mash's naming grammar (sap.ParseAddress). The grammar
// refuses every character a wildcard needs, but the reason names the wildcard so the caller sees REQ-003 at work.
func parseAddress(s string) (address, string) {
	if strings.ContainsAny(s, "*>") {
		return address{}, "wildcards are refused: an entry names one exact address"
	}
	id, err := sap.ParseAddress(s)
	if err != nil {
		return address{}, strings.TrimPrefix(err.Error(), "sap: ")
	}
	return address{id.Owner, id.Group, id.Instance}, ""
}

// parseGroup parses "owner.group". A three-part value is a switch for a single sender.
func parseGroup(s string) (owner, group, reason string) {
	if strings.ContainsAny(s, "*>") {
		return "", "", "wildcards are refused: a switch names one exact group"
	}
	switch parts := strings.Split(s, "."); len(parts) {
	case 2:
		// sap.NewAddress is the grammar; "a" is a name that always passes it.
		if _, err := sap.NewAddress(parts[0], parts[1], "a"); err != nil {
			return "", "", strings.TrimPrefix(err.Error(), "sap: ")
		}
		return parts[0], parts[1], ""
	case 3:
		return "", "", "a switch is set for a group, never for a single sender"
	default:
		return "", "", "a group is two parts joined by a dot"
	}
}

// model is a validated list set in a form the compiler and the checker share.
type model struct {
	owner    string
	switches map[string]map[Verb]Switch // group -> verb -> switch
	senders  []sender                   // sorted by address
	rules    []rule                     // sorted by from, to, verb; one per verb
}

// rule is one verb of one validated group rule. from is "owner.group"; to is "owner.group" or "*".
type rule struct {
	from, to string
	verb     Verb
	effect   RuleEffect
}

// toName is the group part of the rule's To, or "*".
func (r rule) toName() string {
	if r.to == "*" {
		return "*"
	}
	return r.to[strings.IndexByte(r.to, '.')+1:]
}

// covers reports whether the rule's To names the address a (any string of owner.group.x form, a wildcard token in x
// included): every group of owner for "*", otherwise the one group.
func (r rule) covers(owner, a string) bool {
	toks := strings.Split(a, ".")
	if len(toks) < 2 || toks[0] != owner {
		return false
	}
	return r.to == "*" || r.to == toks[0]+"."+toks[1]
}

// ruleAllows returns the allow rules from group g for verb v, in model order.
func (m *model) ruleAllows(g string, v Verb) []rule {
	var out []rule
	for _, r := range m.rules {
		if r.from == g && r.verb == v && r.effect == Allow {
			out = append(out, r)
		}
	}
	return out
}

// ruleReaches reports whether an allow rule from group g reaches group target with any verb.
func (m *model) ruleReaches(g, target string) bool {
	for _, r := range m.rules {
		if r.from == g && r.effect == Allow && (r.to == "*" || r.to == target) {
			return true
		}
	}
	return false
}

// ruleLines are the literal template lines the allow rules of group g generate: publish lines for mail, prompt and
// status, subscribe lines for heartbeat. Compile writes them and Check accepts a wildcard line only if it is one.
func (m *model) ruleLines(g string, v Verb) []string {
	var out []string
	for _, r := range m.ruleAllows(g, v) {
		l := "agents." + v.subject() + "." + m.owner + "." + r.toName() + ".*"
		if !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

type sender struct {
	addr        address
	allow, deny []address // sorted, no duplicates
}

func (m *model) shared(group string, v Verb) bool { return m.switches[group][v] == Shared }

// anyShared reports whether group has a shared verb.
func (m *model) anyShared(group string) bool {
	for _, v := range Verbs {
		if m.shared(group, v) {
			return true
		}
	}
	return false
}

// Validate refuses a list set holding any problem and names every one (REQ-001 to REQ-003, REQ-006's deny rule). It
// is pure. The error is a *ValidationError.
func Validate(ls ListSet) error {
	_, err := validate(ls)
	return err
}

func validate(ls ListSet) (*model, error) {
	var ps []Problem
	bad := func(entry, format string, a ...any) { ps = append(ps, Problem{entry, fmt.Sprintf(format, a...)}) }

	if _, err := sap.NewAddress(ls.Owner, "a", "a"); err != nil {
		bad("owner "+quote(ls.Owner), "%s", strings.TrimPrefix(err.Error(), "sap: "))
	}
	m := &model{owner: ls.Owner, switches: map[string]map[Verb]Switch{}}

	for _, e := range ls.Switches {
		entry := fmt.Sprintf("switch %s %s", quote(e.Group), quote(string(e.Verb)))
		owner, group, reason := parseGroup(e.Group)
		ok := reason == ""
		if !ok {
			bad(entry, "%s", reason)
		} else if owner != ls.Owner {
			bad(entry, "owner %q is not the account's owner %q", owner, ls.Owner)
			ok = false
		}
		if !e.Verb.valid() {
			bad(entry, "unknown verb: use mail, prompt, status or heartbeat")
			ok = false
		}
		if e.Switch != Shared && e.Switch != Closed {
			bad(entry, "unknown switch %q: use shared or closed", string(e.Switch))
			ok = false
		}
		if !ok {
			continue
		}
		g := owner + "." + group
		if _, dup := m.switches[g][e.Verb]; dup {
			bad(entry, "stated twice; a group and verb take one value, even the same one")
			continue
		}
		if m.switches[g] == nil {
			m.switches[g] = map[Verb]Switch{}
		}
		m.switches[g][e.Verb] = e.Switch
	}

	m.rules = validateRules(ls, bad)

	seen := map[string]bool{}
	groupsWithSender := map[string]bool{}
	for _, sl := range ls.Senders {
		addr, reason := parseAddress(sl.Sender)
		if reason != "" {
			bad("sender "+quote(sl.Sender), "%s", reason)
			// The entries of a sender that cannot be named are still checked for shape.
			for _, kind := range []struct {
				name string
				list []string
			}{{"allow", sl.Allow}, {"deny", sl.Deny}} {
				for _, s := range kind.list {
					if _, r := parseAddress(s); r != "" {
						bad(kind.name+" of "+quote(sl.Sender)+": "+quote(s), "%s", r)
					}
				}
			}
			continue
		}
		if addr.owner != ls.Owner {
			bad("sender "+quote(sl.Sender), "owner %q is not the account's owner %q", addr.owner, ls.Owner)
			continue
		}
		if seen[addr.String()] {
			bad("sender "+quote(sl.Sender), "listed twice")
			continue
		}
		seen[addr.String()] = true
		groupsWithSender[addr.groupKey()] = true
		s := sender{addr: addr}
		s.allow = parseList(sl.Allow, "allow", addr, ls.Owner, bad)
		s.deny = parseList(sl.Deny, "deny", addr, ls.Owner, bad)
		for _, d := range s.deny {
			entry := "deny of " + quote(sl.Sender) + ": " + quote(d.String())
			switch {
			case slices.Contains(s.allow, d):
				bad(entry, "also on the allow list; an address is allowed or denied, not both: remove one")
			case d.groupKey() != addr.groupKey() && !m.ruleReaches(addr.groupKey(), d.groupKey()):
				bad(entry, "outside the sender's group %s; a deny takes an address away from a shared verb, and only the owner line is shared", addr.groupKey())
			case len(m.switches[addr.groupKey()]) != len(Verbs):
				// The missing verbs are reported below; no second problem for the same fault.
			case d.groupKey() == addr.groupKey() && !m.anyShared(addr.groupKey()) && !m.ruleReaches(addr.groupKey(), d.groupKey()):
				bad(entry, "group %s has no shared verb, so the deny can only be a mistake (a closed verb reaches only the allow list)", addr.groupKey())
			}
		}
		m.senders = append(m.senders, s)
	}

	groups := make([]string, 0, len(groupsWithSender))
	for g := range groupsWithSender {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		for _, v := range Verbs {
			if _, ok := m.switches[g][v]; !ok {
				bad("group "+quote(g)+" "+quote(string(v)), "no switch; every verb is stated for every group with a sender, and mash infers none from another")
			}
		}
	}

	if len(ps) > 0 {
		return nil, &ValidationError{Problems: ps}
	}
	sort.Slice(m.senders, func(i, j int) bool { return m.senders[i].addr.String() < m.senders[j].addr.String() })
	return m, nil
}

// validateRules validates ls.Rules: exact groups of the owner ("*" only as To), known verbs, a legal effect, and one
// statement per from, to and verb. It returns the rules one per verb, sorted.
func validateRules(ls ListSet, bad func(string, string, ...any)) []rule {
	var out []rule
	seen := map[[3]string]bool{}
	for _, gr := range ls.Rules {
		entry := fmt.Sprintf("rule %s to %s", quote(gr.From), quote(gr.To))
		ok := true
		var from, to string
		if strings.Contains(gr.From, "*") || strings.Contains(gr.From, ">") {
			bad(entry, "wildcards are refused in a rule's from: it names one exact group")
			ok = false
		} else if o, g, reason := parseGroup(gr.From); reason != "" {
			bad(entry, "from: %s", reason)
			ok = false
		} else if o != ls.Owner {
			bad(entry, "from: owner %q is not the account's owner %q", o, ls.Owner)
			ok = false
		} else {
			from = o + "." + g
		}
		switch {
		case gr.To == "*":
			to = "*"
		case strings.ContainsAny(gr.To, "*>"):
			bad(entry, "wildcards are refused in a rule's to: only a lone \"*\" (every group of the owner) is legal")
			ok = false
		default:
			if o, g, reason := parseGroup(gr.To); reason != "" {
				bad(entry, "to: %s", reason)
				ok = false
			} else if o != ls.Owner {
				bad(entry, "to: owner %q is not the account's owner %q", o, ls.Owner)
				ok = false
			} else {
				to = o + "." + g
			}
		}
		eff := gr.Effect
		if eff == "" {
			eff = Allow
		}
		if eff != Allow && eff != Close {
			bad(entry, "unknown effect %q: use allow or close", string(gr.Effect))
			ok = false
		}
		if len(gr.Verbs) == 0 {
			bad(entry, "no verbs")
			ok = false
		}
		for _, v := range gr.Verbs {
			switch {
			case !v.valid():
				bad(entry, "unknown verb %q: use mail, prompt, status or heartbeat", string(v))
				ok = false
			case eff == Close && v != Status && v != Heartbeat:
				bad(entry, "close is legal only for status and heartbeat, which are open unless closed; %s is closed unless a rule allows it", v)
				ok = false
			}
		}
		if !ok {
			continue
		}
		for _, v := range gr.Verbs {
			k := [3]string{from, to, string(v)}
			if seen[k] {
				bad(entry, "%s stated twice for this from and to; a rule, verb and pair take one statement", v)
				continue
			}
			seen[k] = true
			out = append(out, rule{from: from, to: to, verb: v, effect: eff})
		}
	}
	// A close beside an allow of the same verb from the same group that reaches the same group (an equal pair is already
	// refused above) cannot be enforced: the wildcard line the allow gives would still carry the closed address. The
	// only to-forms are an exact group and "*", so two rules overlap when either to is "*".
	for _, c := range out {
		if c.effect != Close {
			continue
		}
		for _, a := range out {
			if a.effect == Allow && a.from == c.from && a.verb == c.verb && (a.to == "*" || c.to == "*") {
				bad(fmt.Sprintf("rule %s to %s", quote(c.from), quote(c.to)),
					"close of %s overlaps the allow of %s from %s to %s: a close may not overlap an allow of the same verb from the same group",
					c.verb, a.verb, quote(a.from), quote(a.to))
			}
		}
	}
	vi := func(v Verb) int { return slices.Index(Verbs, v) }
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.from != b.from {
			return a.from < b.from
		}
		if a.to != b.to {
			return a.to < b.to
		}
		return vi(a.verb) < vi(b.verb)
	})
	return out
}

// parseList parses one allow or deny list, refusing a bad address, another owner and a repeat.
func parseList(in []string, kind string, sender address, owner string, bad func(string, string, ...any)) []address {
	var out []address
	for _, s := range in {
		entry := kind + " of " + quote(sender.String()) + ": " + quote(s)
		a, reason := parseAddress(s)
		switch {
		case reason != "":
			bad(entry, "%s", reason)
		case a.owner != owner:
			bad(entry, "owner %q is not the account's owner %q", a.owner, owner)
		case slices.Contains(out, a):
			bad(entry, "listed twice")
		default:
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

func quote(s string) string { return fmt.Sprintf("%q", s) }
