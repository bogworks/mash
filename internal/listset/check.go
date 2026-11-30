package listset

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/nats-io/jwt/v2"
)

// Check refuses compiled output that would not enforce ls exactly (REQ-006, AT-004). For each sender it expands the
// sender's group template with the sender's tags the way nats-server does at connect (auth.go,
// processUserPermissionsTemplate: allow lines whose tag is missing drop out; if every allow line of a direction drops
// out the server denies everything; a deny line with a missing tag stops the user connecting), then compares what the
// expanded permissions reach, per verb, with what the lists give: the owner line on shared verbs, plus the allow list,
// minus the deny list. It refuses on any address reachable that the lists do not give, and on any the lists give that
// is not reachable.
//
// The addresses compared are every address the list set names plus probes: another instance in each group, another
// group of the owner, another owner. Check also refuses a template with no tag-free allow line in either
// direction, a user that carries permission claims or a tag other than allow: and deny:, a deny-key user without a
// deny tag, and any line outside the fixed set and the agents. subjects the lists give.
//
// A list set that fails Validate is returned as its *ValidationError. Otherwise the error is a *CheckError.
func Check(ls ListSet, c *Compiled) error {
	m, err := validate(ls)
	if err != nil {
		return err
	}
	if c == nil {
		return &CheckError{Problems: []Problem{{"compiled policy", "is nil"}}}
	}
	var ps []Problem
	bad := func(entry, format string, a ...any) { ps = append(ps, Problem{entry, fmt.Sprintf(format, a...)}) }

	if c.Owner != m.owner {
		bad("compiled owner "+quote(c.Owner), "is not the list set's owner %q", m.owner)
	}

	senderGroups := map[string]bool{}
	for _, s := range m.senders {
		senderGroups[s.addr.groupKey()] = true
	}
	templates := map[string]jwt.Permissions{}
	for _, t := range c.Templates {
		entry := "template " + quote(t.Group)
		if !senderGroups[t.Group] {
			bad(entry, "belongs to no group that has a sender")
			continue
		}
		if _, dup := templates[t.Group]; dup {
			bad(entry, "appears twice")
			continue
		}
		templates[t.Group] = t.Permissions
		if !slices.ContainsFunc(t.Permissions.Pub.Allow, tagFree) {
			bad(entry, "no publish allow line that needs no tag: a user whose tags are all missing would be left unrestricted or unable to reach its own inbox (REQ-006)")
		}
		if !slices.ContainsFunc(t.Permissions.Sub.Allow, tagFree) {
			bad(entry, "no subscribe allow line that needs no tag (REQ-006)")
		}
	}
	for g := range senderGroups {
		if _, ok := templates[g]; !ok {
			bad("template "+quote(g), "missing for a group that has a sender")
		}
	}

	users := map[string]User{}
	for _, u := range c.Users {
		if _, dup := users[u.Sender]; dup {
			bad("user "+quote(u.Sender), "appears twice")
			continue
		}
		users[u.Sender] = u
	}
	known := map[string]bool{}
	for _, s := range m.senders {
		known[s.addr.String()] = true
	}
	for _, u := range c.Users {
		if !known[u.Sender] {
			bad("user "+quote(u.Sender), "is not a sender of the list set")
		}
	}

	universe := universeOf(m)
	for _, s := range m.senders {
		who := "sender " + s.addr.String()
		u, ok := users[s.addr.String()]
		if !ok {
			bad(who, "has no user")
			continue
		}
		tpl, ok := templates[s.addr.groupKey()]
		if !ok {
			continue
		}
		if !claimsEmpty(u.Permissions) {
			bad(who, "its user JWT carries permission claims; a user signed by a scoped key carries tags only")
		}
		if u.Name != s.addr.instance {
			bad(who, "user name %q is not the sender's instance part %q, which the template's {{name()}} expands to", u.Name, s.addr.instance)
		}
		for _, t := range u.Tags {
			if !strings.HasPrefix(t, AllowTag+":") && !strings.HasPrefix(t, DenyTag+":") {
				bad(who, "tag %q is neither allow: nor deny:", t)
			}
		}
		p, err := expandPermissions(tpl, u.Name, u.Tags)
		if err != nil {
			bad(who, "cannot connect: %v", err)
			continue
		}
		m.checkSender(s, p, universe, bad)
	}

	if len(ps) > 0 {
		return &CheckError{Problems: ps}
	}
	return nil
}

// checkSender is the per-sender part of Check, shared with CheckEndpoints: it refuses every expanded allow line the lists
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
	// The addresses its own expanded lines name join the universe, so a tag that names an address no list gives is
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
// its group allow, plus the allow list, minus the deny list (a deny beats a rule). Under a policy the allow and deny lists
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

// claimsEmpty reports whether l is the empty claim set a scoped-key user must carry.
func claimsEmpty(l jwt.UserPermissionLimits) bool {
	return l.Pub.Empty() && l.Sub.Empty() && l.Resp == nil &&
		len(l.Src) == 0 && len(l.Times) == 0 && l.Locale == "" &&
		l.Subs == 0 && l.Data == 0 && l.Payload == 0 &&
		!l.BearerToken && !l.ProxyRequired && len(l.AllowedConnectionTypes) == 0
}

func tagFree(line string) bool {
	for _, tok := range mustacheRE.FindAllString(line, -1) {
		op := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(tok, "{{"), "}}")))
		if strings.HasPrefix(op, "tag(") || strings.HasPrefix(op, "account-tag(") {
			return false
		}
	}
	return true
}

// expanded is a user's permissions after the server filled in the template.
type expanded struct {
	pubAllow, pubDeny, subAllow, subDeny []string
	pubOpen, subOpen                     bool // no allow list at all: the server restricts nothing
}

// mustacheRE is the server's template pattern (auth.go).
var mustacheRE = regexp.MustCompile(`{{2}([^}]+)}{2}`)

// expandPermissions fills tpl in for a user with the given name and tags, as nats-server's
// processUserPermissionsTemplate does: the lists are processed in the order sub allow, sub deny, pub allow, pub deny;
// a deny list fails on a missing tag or an invalid subject, an allow list drops the line; an allow list that was not
// empty and is empty afterwards gains a deny of everything.
func expandPermissions(tpl jwt.Permissions, name string, tags []string) (*expanded, error) {
	var e expanded
	var err error
	if e.subAllow, err = expandList(tpl.Sub.Allow, name, tags, false); err != nil {
		return nil, err
	}
	if e.subDeny, err = expandList(tpl.Sub.Deny, name, tags, true); err != nil {
		return nil, err
	}
	if e.pubAllow, err = expandList(tpl.Pub.Allow, name, tags, false); err != nil {
		return nil, err
	}
	if e.pubDeny, err = expandList(tpl.Pub.Deny, name, tags, true); err != nil {
		return nil, err
	}
	e.subOpen, e.pubOpen = len(tpl.Sub.Allow) == 0, len(tpl.Pub.Allow) == 0
	if len(tpl.Sub.Allow) > 0 && len(e.subAllow) == 0 {
		e.subDeny = append(e.subDeny, ">")
	}
	if len(tpl.Pub.Allow) > 0 && len(e.pubAllow) == 0 {
		e.pubDeny = append(e.pubDeny, ">")
	}
	return &e, nil
}

// maxTemplateExpansions is nats-server's maxPermTemplateSubjectExpansions (server/auth.go, v2.15.1): the most subjects
// one permission list may expand to. The server counts per list (sub allow, sub deny, pub allow, pub deny each have
// their own budget) and cumulatively over the list's lines: before a line with a tag token expands, its product of tag
// value counts must not exceed the limit, and the subjects already emitted for the list plus that product must not
// either. Lines without a tag token are emitted unchecked, so a list can end above the limit when they come last.
const maxTemplateExpansions = 4096

// errTemplateExpansionLimit is the server's errPermTemplateExpansionLimit; the connection is refused with it.
var errTemplateExpansionLimit = errors.New("template expansion exceeds limit")

func expandList(list []string, name string, tags []string, failOnBadSubject bool) ([]string, error) {
	var out []string
	for _, line := range list {
		toks := mustacheRE.FindAllString(line, -1)
		if len(toks) == 0 {
			out = append(out, line)
			continue
		}
		values := make([][]string, len(toks))
		hasTag := false
		for i, tk := range toks {
			op := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(tk, "{{"), "}}"))
			switch {
			case strings.EqualFold(op, "name()"):
				values[i] = []string{name}
			case len(op) >= 4 && strings.EqualFold(op[:4], "tag(") && strings.HasSuffix(op, ")"):
				hasTag = true
				prefix := strings.ToLower(strings.TrimSuffix(op[4:], ")")) + ":"
				for _, t := range tags {
					if strings.HasPrefix(t, prefix) {
						values[i] = append(values[i], strings.TrimPrefix(t, prefix))
					}
				}
				if len(values[i]) == 0 {
					if failOnBadSubject {
						return nil, fmt.Errorf("generated invalid subject %q: %q is not defined: every user of a key with a tag-driven deny line needs a deny tag", line, op[4:len(op)-1])
					}
					values[i] = []string{" "} // the server's invalid-subject marker; the line is dropped below
				}
			default:
				return nil, fmt.Errorf("template operation in %q: %q is not defined", line, op)
			}
		}
		if hasTag {
			n := 1
			for _, v := range values {
				if n > maxTemplateExpansions/len(v) {
					return nil, fmt.Errorf("%w: %d", errTemplateExpansionLimit, maxTemplateExpansions)
				}
				n *= len(v)
			}
			if len(out) > maxTemplateExpansions-n {
				return nil, fmt.Errorf("%w: %d", errTemplateExpansionLimit, maxTemplateExpansions)
			}
		}
		for _, combo := range product(values) {
			s := line
			for j, tk := range toks {
				s = strings.ReplaceAll(s, tk, combo[j])
			}
			switch {
			case validSubject(s):
				out = append(out, s)
			case failOnBadSubject:
				return nil, errors.New("generated invalid subject")
			}
		}
	}
	return out, nil
}

func product(vals [][]string) [][]string {
	out := [][]string{nil}
	for _, vs := range vals {
		var next [][]string
		for _, prefix := range out {
			for _, v := range vs {
				next = append(next, append(slices.Clone(prefix), v))
			}
		}
		out = next
	}
	return out
}

// validSubject is nats-server's IsValidSubject: no empty or blank token, and '>' only as the last token.
func validSubject(s string) bool {
	if s == "" {
		return false
	}
	toks := strings.Split(s, ".")
	for i, t := range toks {
		if t == "" || strings.ContainsAny(t, "\t\n\f\r ") {
			return false
		}
		if t == ">" && i != len(toks)-1 {
			return false
		}
	}
	return true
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

// effective returns, for sender, the addresses it reaches per verb once its tags are expanded through its template.
func effective(ls ListSet, c *Compiled, sender string) (map[Verb][]string, error) {
	m, err := validate(ls)
	if err != nil {
		return nil, err
	}
	return reachOver(c, sender, universeNamed(m))
}

// reachOver is the simulation behind effective and DryRun: the addresses of universe that sender reaches per verb
// once its tags are expanded through its group's template, the way nats-server does it (expandPermissions and
// expanded.reach, the same code Check uses). Each slice is sorted.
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

// expandSender finds sender's user and group template in c and expands the template with the user's name and tags.
func expandSender(c *Compiled, sender string) (*expanded, error) {
	var tpl *Template
	var user *User
	for i := range c.Users {
		if c.Users[i].Sender == sender {
			user = &c.Users[i]
		}
	}
	if user == nil {
		return nil, fmt.Errorf("no user %s", sender)
	}
	a, reason := parseAddress(sender)
	if reason != "" {
		return nil, errors.New(reason)
	}
	for i := range c.Templates {
		if c.Templates[i].Group == a.groupKey() {
			tpl = &c.Templates[i]
		}
	}
	if tpl == nil {
		return nil, fmt.Errorf("no template %s", a.groupKey())
	}
	return expandPermissions(tpl.Permissions, user.Name, user.Tags)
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

// ReachOf returns, for sender in c, the addresses of universe it reaches per verb once its tags are expanded through
// its group's template, the way nats-server does it: the simulation behind DryRun. Each slice is sorted. It is an error
// for c to have no user or no template for sender.
func ReachOf(c *Compiled, sender string, universe []string) (map[Verb][]string, error) {
	return reachOver(c, sender, universe)
}

// Subject returns the subject a sender uses for verb v towards address: a publish subject for mail, prompt and status,
// and the subject a sender subscribes to for heartbeat.
func Subject(v Verb, address string) string { return subj(address, v) }
