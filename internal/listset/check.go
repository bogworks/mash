package listset

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/nats-io/jwt/v2"
)

// checkSender is the per-sender part of Check, shared with Check: it refuses every expanded allow line the lists
// could not have asked for, a missing fixed grant, any reach that differs from what the lists give (over universe and
// the addresses the sender's own lines name) and the grants no list gives (another sender's heartbeat, another
// address's prompt, status or mail subject). p is the sender's permissions after expansion.
func (m *model) checkSender(s sender, p *expanded, universe []string, bad func(entry, format string, a ...any)) {
	who := "sender " + s.addr.String()
	for _, line := range p.pubAllow {
		if r := m.lineRefusal(s, "pub", line); r != "" {
			bad(who, "publish line %q: %s", line, r)
		}
	}
	for _, line := range p.subAllow {
		if r := m.lineRefusal(s, "sub", line); r != "" {
			bad(who, "subscribe line %q: %s", line, r)
		}
	}
	// Every fixed grant the sender needs must be present and survive the deny lines.
	flat := s.addr.owner + "_" + s.addr.group + "_" + s.addr.instance
	for _, line := range fixedPub(subj(s.addr.String(), Heartbeat), PolicySubject(s.addr.owner), s.addr.owner, flat) {
		if !slices.Contains(p.pubAllow, line) || !p.canPub(concrete(line)) {
			bad(who, "required publish grant %q is missing or denied: %s", line, fixedBreaks(line))
		}
	}
	for _, line := range []string{
		"_INBOX." + s.addr.owner + "." + flat + ".>",
		subj(s.addr.String(), Prompt),
		subj(s.addr.String(), Status),
		"$SRV.>",
	} {
		if !slices.Contains(p.subAllow, line) || !p.canSub(concrete(line)) {
			bad(who, "required subscribe grant %q is missing or denied: %s", line, fixedBreaks(line))
		}
	}
	// The addresses its own expanded lines name join the universe, so a line that names an address no list gives is
	// compared too.
	uni := slices.Clone(universe)
	for _, line := range slices.Concat(p.pubAllow, p.subAllow) {
		if toks := strings.Split(line, "."); len(toks) == 5 && toks[0] == "agents" {
			uni = append(uni, strings.Join(toks[2:], "."))
		}
	}
	slices.Sort(uni)
	uni = slices.Compact(uni)
	for _, v := range Verbs {
		want := wantReach(m, s, v, uni)
		got := p.reach(v, uni)
		for _, a := range uni {
			switch {
			case got[a] && !want[a]:
				bad(who+", verb "+string(v), "%s %s, which its lists do not give", reachWord(v), a)
			case !got[a] && want[a]:
				bad(who+", verb "+string(v), "cannot %s %s, which its lists give", reachVerb(v), a)
			}
		}
	}
	// What no list gives: publishing another sender's heartbeat, and subscribing to prompts, status or mail of any
	// address but its own.
	self := s.addr.String()
	for _, a := range uni {
		if a != self && p.canPub(subj(a, Heartbeat)) {
			bad(who+", verb heartbeat", "may publish the heartbeat of %s; a sender publishes only its own", a)
		}
		for _, v := range []Verb{Prompt, Status} {
			if a != self && p.canSub(subj(a, v)) {
				bad(who+", verb "+string(v), "may subscribe to the %s subject of %s; a sender serves only its own", v, a)
			}
		}
		if p.canSub(subj(a, Mail)) {
			bad(who+", verb mail", "may subscribe to the mail subject of %s; mail is read from the sender's own inbox stream only", a)
		}
	}
}

// concrete is a literal subject that line matches: a final '>' becomes one token.
func concrete(line string) string {
	if strings.HasSuffix(line, ".>") {
		return strings.TrimSuffix(line, ">") + "x"
	}
	return line
}

// fixedBreaks says what stops working without the fixed grant line.
func fixedBreaks(line string) string {
	switch {
	case isPolicySubject(line):
		return "the sender cannot ask the policy responder what it may reach"
	case strings.HasPrefix(line, "agents.hb."):
		return "the sender's own heartbeat is not published"
	case strings.HasPrefix(line, "agents.prompt."), strings.HasPrefix(line, "agents.status."):
		return "the sender cannot serve its own " + strings.Split(line, ".")[1] + " subject"
	case strings.HasPrefix(line, "_INBOX."):
		return "replies and inbox deliveries to the sender do not work"
	case strings.HasPrefix(line, "$SRV."):
		return "the sender cannot use or answer the service API"
	case strings.HasPrefix(line, "$KV.") || strings.Contains(line, "KV_"):
		return "the directory or lease cannot be read or renewed"
	default:
		return "inbox delivery through JetStream breaks"
	}
}

func reachWord(v Verb) string {
	if v == Heartbeat {
		return "may watch the heartbeat of"
	}
	return "may publish " + string(v) + " to"
}

func reachVerb(v Verb) string {
	if v == Heartbeat {
		return "watch the heartbeat of"
	}
	return "publish " + string(v) + " to"
}

// isPolicySubject reports whether line is a policy responder subject, agents.policy.<owner>: three tokens, no address.
func isPolicySubject(line string) bool {
	toks := strings.Split(line, ".")
	return len(toks) == 3 && toks[0] == "agents" && toks[1] == "policy"
}

func subj(address string, v Verb) string { return "agents." + v.subject() + "." + address }

// wantReach is the set the lists give a sender for verb v: the owner line on a shared verb, plus what the group rules of
// its group allow, plus the allow list, minus the deny list (a deny beats a rule) and what a deny rule covers (a deny beats everything). Under a policy the allow and deny lists
// (exceptions) count for mail and prompt only.
//
// The owner line covers the whole group, including names no list mentions, so the universe's probe in the group is
// part of it.
func wantReach(m *model, s sender, v Verb, universe []string) map[string]bool {
	want := map[string]bool{}
	if m.shared(s.addr.groupKey(), v) {
		for _, a := range universe {
			if strings.HasPrefix(a, s.addr.groupKey()+".") {
				want[a] = true
			}
		}
	}
	// The group rules of the sender's group reach every address of the universe their To names, the owner's only.
	for _, r := range m.ruleAllows(s.addr.groupKey(), v) {
		for _, a := range universe {
			if r.covers(m.owner, a) {
				want[a] = true
			}
		}
	}
	if m.exceptionVerb(v) {
		for _, a := range s.allow {
			want[a.String()] = true
		}
		for _, d := range s.deny {
			delete(want, d.String())
		}
	}
	// A deny rule of the sender's group beats the owner line, an allow rule and an allow exception alike (NATS: a deny
	// line beats any allow line), so what it covers is out of reach.
	for a := range want {
		if m.ruleDenying(s.addr.groupKey(), v, a) != nil {
			delete(want, a)
		}
	}
	return want
}

// universeAll is every address the list set names.
func (m *model) universeAll() []address {
	seen := map[address]bool{}
	var out []address
	add := func(a address) {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	for _, s := range m.senders {
		add(s.addr)
		for _, a := range s.allow {
			add(a)
		}
		for _, d := range s.deny {
			add(d)
		}
	}
	return out
}

// universeOf is every address the list set names plus probes: an instance no list names in each group the set
// mentions, another group of the owner, and another owner.
func universeOf(m *model) []string {
	named := m.universeAll()
	taken := map[string]bool{}
	usedGroups := map[string]bool{}
	for _, a := range named {
		taken[a.String()] = true
		usedGroups[a.group] = true
	}
	// A group a rule names is probed too, so a rule's line is compared even when no address of its group is named.
	var ruleGroups []address
	for _, r := range m.rules {
		if r.to != "*" {
			g := address{m.owner, r.toName(), ""}
			ruleGroups = append(ruleGroups, g)
			usedGroups[g.group] = true
		}
	}
	free := func(owner, group, instance string) address {
		a := address{owner, group, instance}
		for i := 2; taken[a.String()]; i++ {
			a.instance = fmt.Sprintf("%s%d", instance, i)
		}
		taken[a.String()] = true
		return a
	}
	freeGroup := "probe-group"
	for usedGroups[freeGroup] {
		freeGroup += "x"
	}
	out := slices.Clone(named)
	groups := map[string]address{}
	for _, a := range named {
		groups[a.groupKey()] = a
	}
	for _, a := range ruleGroups {
		if _, ok := groups[a.groupKey()]; !ok {
			groups[a.groupKey()] = a
		}
	}
	keys := make([]string, 0, len(groups))
	for g := range groups {
		keys = append(keys, g)
	}
	sort.Strings(keys)
	for _, g := range keys {
		a := groups[g]
		out = append(out, free(a.owner, a.group, "probe-instance"))
		out = append(out, free("probe-owner", a.group, "probe-instance"))
	}
	out = append(out, free(m.owner, freeGroup, "probe-instance"))
	res := make([]string, len(out))
	for i, a := range out {
		res[i] = a.String()
	}
	slices.Sort(res)
	return slices.Compact(res)
}

// fixedLines are the non-agents lines a sender's expanded template may hold: publish, then subscribe.
func fixedLines(s sender) (pub, sub []string) {
	flat := s.addr.owner + "_" + s.addr.group + "_" + s.addr.instance
	for _, l := range fixedPub("", PolicySubject(s.addr.owner), s.addr.owner, flat) {
		if (!strings.HasPrefix(l, "agents.") || isPolicySubject(l)) && l != "" {
			pub = append(pub, l)
		}
	}
	return pub, []string{"_INBOX." + s.addr.owner + "." + flat + ".>", "$SRV.>"}
}

// lineRefusal says why an expanded allow line is not one the lists could have asked for, or "".
func (m *model) lineRefusal(s sender, dir, line string) string {
	toks := strings.Split(line, ".")
	if toks[0] != "agents" || isPolicySubject(line) {
		pub, sub := fixedLines(s)
		fixed := pub
		if dir == "sub" {
			fixed = sub
		}
		if !slices.Contains(fixed, line) {
			return "is neither an agents. subject nor one of the sender's fixed lines"
		}
		return ""
	}
	if len(toks) != 5 {
		return "is not a five-token address subject"
	}
	var v Verb
	for _, x := range Verbs {
		if toks[1] == x.subject() {
			v = x
		}
	}
	if v == "" {
		return fmt.Sprintf("has verb %q, which is none of mail, prompt, status, hb", toks[1])
	}
	if toks[2] != m.owner {
		return fmt.Sprintf("owner %q is not the account's owner %q", toks[2], m.owner)
	}
	own := s.addr.String()
	lit := toks[2] + "." + toks[3] + "." + toks[4]
	switch {
	case dir == "pub" && v == Heartbeat:
		if lit != own {
			return "lets the sender publish a heartbeat that is not its own"
		}
		return ""
	case dir == "sub" && v == Mail:
		return "lets the sender subscribe to mail subjects; mail is read from its own inbox stream only"
	case dir == "sub" && (v == Prompt || v == Status):
		if lit != own {
			return "lets the sender serve a " + string(v) + " subject that is not its own"
		}
		return ""
	}
	if toks[4] == "*" && slices.Contains(m.ruleLines(s.addr.groupKey(), v), line) {
		// A literal line a group rule of the sender's group generates, the only wildcard lines beside the owner line.
		return ""
	}
	if toks[4] == "*" {
		if toks[3] != s.addr.group || strings.ContainsAny(toks[3], "*>") {
			return "is a wildcard outside the sender's group"
		}
		if !m.shared(s.addr.groupKey(), v) {
			return "is an owner line on a verb that is not shared"
		}
		return ""
	}
	if strings.ContainsAny(line[len("agents."):], "*>") {
		return "holds a wildcard that is not the owner line"
	}
	if _, reason := parseAddress(toks[2] + "." + toks[3] + "." + toks[4]); reason != "" {
		return "does not name a valid address: " + reason
	}
	return ""
}

// expanded is an endpoint's permissions as the server enforces them.
type expanded struct {
	pubAllow, pubDeny, subAllow, subDeny []string
	pubOpen, subOpen                     bool // no allow list at all: the server restricts nothing
}

// expandPermissions is an endpoint template as the server enforces it: the lines are literal, so nothing is filled in.
// A direction with no allow list restricts nothing (open).
func expandPermissions(tpl jwt.Permissions) *expanded {
	return &expanded{
		pubAllow: tpl.Pub.Allow, pubDeny: tpl.Pub.Deny, subAllow: tpl.Sub.Allow, subDeny: tpl.Sub.Deny,
		pubOpen: len(tpl.Pub.Allow) == 0, subOpen: len(tpl.Sub.Allow) == 0,
	}
}

// subjectMatches reports whether literal subject is matched by filter: '*' matches one token, a final '>' one or
// more.
func subjectMatches(filter, subject string) bool {
	f, s := strings.Split(filter, "."), strings.Split(subject, ".")
	for i, ft := range f {
		if ft == ">" && i == len(f)-1 {
			return len(s) > i
		}
		if i >= len(s) || (ft != "*" && ft != s[i]) {
			return false
		}
	}
	return len(f) == len(s)
}

func matchAny(filters []string, subject string) bool {
	return slices.ContainsFunc(filters, func(f string) bool { return subjectMatches(f, subject) })
}

func (e *expanded) canPub(subject string) bool {
	return (e.pubOpen || matchAny(e.pubAllow, subject)) && !matchAny(e.pubDeny, subject)
}

func (e *expanded) canSub(subject string) bool {
	return (e.subOpen || matchAny(e.subAllow, subject)) && !matchAny(e.subDeny, subject)
}

// reach is the set of addresses of universe the user reaches with verb v: a publish for mail, prompt and status, a
// subscription for heartbeat.
func (e *expanded) reach(v Verb, universe []string) map[string]bool {
	out := map[string]bool{}
	for _, a := range universe {
		if v == Heartbeat && e.canSub(subj(a, v)) || v != Heartbeat && e.canPub(subj(a, v)) {
			out[a] = true
		}
	}
	return out
}

// reachOver is the simulation behind ReachOf and DryRun: the addresses of universe that sender reaches per verb through
// its endpoint template, the way nats-server does it (expanded.reach, the same code Check uses). Each slice is sorted.
func reachOver(c *Compiled, sender string, universe []string) (map[Verb][]string, error) {
	p, err := expandSender(c, sender)
	if err != nil {
		return nil, err
	}
	return reachExpanded(p, universe), nil
}

// reachExpanded is the addresses of universe the expanded permissions p reach per verb. Each slice is sorted.
func reachExpanded(p *expanded, universe []string) map[Verb][]string {
	out := map[Verb][]string{}
	for _, v := range Verbs {
		for _, addr := range universe {
			if p.reach(v, []string{addr})[addr] {
				out[v] = append(out[v], addr)
			}
		}
		slices.Sort(out[v])
	}
	return out
}

// expandSender finds sender's endpoint in c.
func expandSender(c *Compiled, sender string) (*expanded, error) {
	i := slices.IndexFunc(c.Endpoints, func(e EndpointTemplate) bool { return e.Sender == sender })
	if i < 0 {
		return nil, fmt.Errorf("no endpoint %s", sender)
	}
	return expandPermissions(c.Endpoints[i].Permissions), nil
}

// universeNamed is the addresses the list set names, sorted.
func universeNamed(m *model) []string {
	var out []string
	for _, a := range m.universeAll() {
		out = append(out, a.String())
	}
	slices.Sort(out)
	return out
}

// Subject returns the subject a sender uses for verb v towards address: a publish subject for mail, prompt and status,
// and the subject a sender subscribes to for heartbeat.
func Subject(v Verb, address string) string { return subj(address, v) }
