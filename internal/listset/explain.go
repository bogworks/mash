package listset

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// RawClientLimit is the sentence every answer of Show and Explain carries (REQ-010): the lists do not close the
// reply and plumbing subjects.
const RawClientLimit = "The reply and plumbing subjects stay open whatever the lists say: a raw client can send data to another address on them. The lists govern who may mail, prompt, probe and watch whom, not who may communicate at all."

// DescribesListSet is the Describes value of an answer about the list set. A sender's installed credential, which
// would be "installed_credential", comes later; every answer says which of the two it describes.
const DescribesListSet = "list_set"

// Reason is why a verb is allowed or refused for a sender and a receiver.
type Reason string

// The reasons, in order of precedence when more than one holds: deny (on a shared verb), allow, owner line, no entry.
const (
	// ReasonOwnerLine: the receiver is in the sender's group and the verb is shared there.
	ReasonOwnerLine Reason = "owner_line"
	// ReasonAllow (JSON "allow_tag", kept for stable output): the receiver is on the sender's allow list.
	ReasonAllow Reason = "allow_tag"
	// ReasonDeny (JSON "deny_tag", kept for stable output): the receiver is on the sender's deny list on a shared verb, which beats the owner line.
	// Deny lines exist only for shared verbs, so a closed verb reports ReasonNoEntry instead.
	ReasonDeny Reason = "deny_tag"
	// ReasonNoEntry: nothing grants it. The verb is closed in the group, or the receiver is outside the group, and
	// there is no allow entry.
	ReasonNoEntry Reason = "no_entry"
	// ReasonRule: a group rule of the sender's group allows the verb to the receiver's group. The Detail names the
	// rule.
	ReasonRule Reason = "rule"
)

// View is the answer of Show: the list set in force. It is plain data; json.Marshal of equal inputs, given in any
// order, yields identical bytes, and every slice is non-nil.
//
// Whether the list set is applied comes with the apply path and is not part of View yet.
type View struct {
	// Describes is DescribesListSet.
	Describes string `json:"describes"`
	// Generation is the generation of the list set in force, as the caller read it from the generation record.
	Generation uint64 `json:"generation"`
	// Owner is the account's owner.
	Owner string `json:"owner"`
	// Switches is every group and verb switch, sorted by group, then verb in Verbs order.
	Switches []SwitchView `json:"switches"`
	// Rules is every group rule, one row per verb, sorted by from, to and verb. Absent for a list set without rules.
	Rules []RuleView `json:"rules,omitempty"`
	// Senders is one entry per sender, sorted by sender.
	Senders []SenderView `json:"senders"`
	// RawClientLimit is RawClientLimit.
	RawClientLimit string `json:"raw_client_limit"`
}

// SwitchView is one group's setting of one verb.
type SwitchView struct {
	Group  string `json:"group"`
	Verb   Verb   `json:"verb"`
	Switch Switch `json:"switch"`
}

// RuleView is one verb of one group rule. To is "owner.group" or "*".
type RuleView struct {
	From   string     `json:"from"`
	To     string     `json:"to"`
	Verb   Verb       `json:"verb"`
	Effect RuleEffect `json:"effect"`
}

// SenderView is one sender's lists, its effective reach, and the subjects open to it whatever the lists say.
type SenderView struct {
	Sender string `json:"sender"`
	// Allow and Deny are the sender's lists, sorted.
	Allow []string `json:"allow"`
	Deny  []string `json:"deny"`
	// Reach has one entry per verb in Verbs order: what the compiled credential grants over the addresses the set
	// names.
	Reach []VerbReach `json:"reach"`
	// OpenSubjects are the sender's subjects that hold whatever the lists say.
	OpenSubjects OpenSubjects `json:"open_subjects"`
}

// VerbReach is the receivers a sender reaches with one verb, sorted.
type VerbReach struct {
	Verb      Verb     `json:"verb"`
	Receivers []string `json:"receivers"`
}

// OpenSubjects are the non-agents. lines of a sender's expanded template: replies, the service API, JetStream and KV
// plumbing, and its own inbox prefix. Both lists are sorted. A raw client can use them to reach another address
// (see RawClientLimit).
type OpenSubjects struct {
	Publish   []string `json:"publish"`
	Subscribe []string `json:"subscribe"`
}

// Explanation is the answer of Explain: per verb, whether a sender may reach a receiver and why. Every slice is
// non-nil.
type Explanation struct {
	// Describes is DescribesListSet.
	Describes string `json:"describes"`
	Sender    string `json:"sender"`
	Receiver  string `json:"receiver"`
	// Verbs has one entry per verb in Verbs order.
	Verbs []VerbExplanation `json:"verbs"`
	// OpenSubjects are the sender's subjects that hold whatever the lists say.
	OpenSubjects OpenSubjects `json:"open_subjects"`
	// Exception is the sender's exception naming the receiver, with the verbs it gains or loses for the pair, when the
	// list set has rules and such an exception exists. Absent otherwise.
	Exception *ExceptionImpact `json:"exception,omitempty"`
	// RawClientLimit is RawClientLimit.
	RawClientLimit string `json:"raw_client_limit"`
}

// VerbExplanation is the answer for one verb. Detail is one plain sentence.
type VerbExplanation struct {
	Verb    Verb   `json:"verb"`
	Allowed bool   `json:"allowed"`
	Reason  Reason `json:"reason"`
	Detail  string `json:"detail"`
}

// Show describes the list set ls in force (REQ-010): its switches, and for each sender its lists, its effective
// reach and its open subjects. c is the compiled output of ls. generation is the generation of the list set in
// force; the generation record lives elsewhere, so the caller passes it in. Show is pure.
//
// A ListSet that fails Validate returns that error. Reach is computed from c, the endpoint template, not from
// the lists, so a c that does not match ls shows what c would grant.
func Show(ls ListSet, c *Compiled, generation uint64) (View, error) {
	m, err := validate(ls)
	if err != nil {
		return View{}, err
	}
	if c == nil {
		return View{}, errors.New("no compiled list set")
	}
	v := View{
		Describes:      DescribesListSet,
		Generation:     generation,
		Owner:          m.owner,
		Switches:       []SwitchView{},
		Senders:        []SenderView{},
		RawClientLimit: RawClientLimit,
	}
	groups := make([]string, 0, len(m.switches))
	for g := range m.switches {
		groups = append(groups, g)
	}
	slices.Sort(groups)
	for _, g := range groups {
		for _, verb := range Verbs {
			if sw, ok := m.switches[g][verb]; ok {
				v.Switches = append(v.Switches, SwitchView{Group: g, Verb: verb, Switch: sw})
			}
		}
	}
	for _, r := range m.rules {
		v.Rules = append(v.Rules, RuleView{From: r.from, To: r.to, Verb: r.verb, Effect: r.effect})
	}
	named := universeNamed(m)
	for _, s := range m.senders {
		who := s.addr.String()
		reach, err := reachOver(c, who, named)
		if err != nil {
			return View{}, err
		}
		open, err := openSubjects(c, who)
		if err != nil {
			return View{}, err
		}
		sv := SenderView{
			Sender:       who,
			Allow:        addrStrings(s.allow),
			Deny:         addrStrings(s.deny),
			Reach:        []VerbReach{},
			OpenSubjects: open,
		}
		for _, verb := range Verbs {
			sv.Reach = append(sv.Reach, VerbReach{Verb: verb, Receivers: nonNil(reach[verb])})
		}
		v.Senders = append(v.Senders, sv)
	}
	return v, nil
}

// Explain says, for sender and receiver, per verb, whether the list set ls allows it and why (REQ-010). The reason
// is derived from the lists (deny beats allow, allow beats the owner line, then no entry) and the answer from the
// compiled endpoint template c, as the server enforces it; if the two disagree, c does not match ls and Explain
// returns an error. Explain is pure.
//
// It returns an error for a ListSet that fails Validate, a sender the set does not list, and a receiver that is not
// a valid three-part address in the set's owner. The receiver need not be named in the set.
func Explain(ls ListSet, c *Compiled, sender, receiver string) (Explanation, error) {
	m, err := validate(ls)
	if err != nil {
		return Explanation{}, err
	}
	if c == nil {
		return Explanation{}, errors.New("no compiled list set")
	}
	sa, reason := parseAddress(sender)
	if reason != "" {
		return Explanation{}, fmt.Errorf("sender %q: %s", sender, reason)
	}
	idx := -1
	for i := range m.senders {
		if m.senders[i].addr == sa {
			idx = i
		}
	}
	if idx < 0 {
		return Explanation{}, fmt.Errorf("sender %q is not in the list set", sender)
	}
	s := m.senders[idx]
	ra, reason := parseAddress(receiver)
	if reason != "" {
		return Explanation{}, fmt.Errorf("receiver %q: %s", receiver, reason)
	}
	if ra.owner != m.owner {
		return Explanation{}, fmt.Errorf("receiver %q: owner %q is not the list set's owner %q", receiver, ra.owner, m.owner)
	}
	who, to := sa.String(), ra.String()
	reach, err := reachOver(c, who, []string{to})
	if err != nil {
		return Explanation{}, err
	}
	open, err := openSubjects(c, who)
	if err != nil {
		return Explanation{}, err
	}
	e := Explanation{
		Describes:      DescribesListSet,
		Sender:         who,
		Receiver:       to,
		Verbs:          []VerbExplanation{},
		OpenSubjects:   open,
		RawClientLimit: RawClientLimit,
	}
	if len(m.rules) > 0 {
		switch {
		case slices.Contains(s.deny, ra):
			im := m.impactOf(s, ra, ExceptionDeny)
			e.Exception = &im
		case slices.Contains(s.allow, ra):
			im := m.impactOf(s, ra, ExceptionAllow)
			e.Exception = &im
		}
	}
	group := sa.groupKey()
	inGroup := ra.groupKey() == group
	for _, verb := range Verbs {
		var ve VerbExplanation
		withRules := len(m.rules) > 0
		denyLine := m.shared(group, verb) || len(m.ruleAllows(group, verb)) > 0
		rl, closed := m.ruleFor(group, verb, ra)
		switch {
		case m.exceptionVerb(verb) && slices.Contains(s.deny, ra) && denyLine:
			detail := fmt.Sprintf("%q is on the deny list", to)
			if withRules {
				detail = fmt.Sprintf("exception: %q is on the deny list of %s, and a deny beats a rule and the owner line", to, who)
			}
			ve = VerbExplanation{verb, false, ReasonDeny, detail}
		case m.exceptionVerb(verb) && slices.Contains(s.allow, ra):
			detail := fmt.Sprintf("%q is on the allow list", to)
			if withRules {
				detail = fmt.Sprintf("exception: %q is on the allow list of %s", to, who)
			}
			ve = VerbExplanation{verb, true, ReasonAllow, detail}
		case inGroup && m.shared(group, verb):
			ve = VerbExplanation{verb, true, ReasonOwnerLine, fmt.Sprintf("group %q shares %s", group, verb)}
		case rl != nil && !closed:
			ve = VerbExplanation{verb, true, ReasonRule, fmt.Sprintf("rule %q to %q allows %s", rl.from, rl.to, verb)}
		case rl != nil && closed:
			ve = VerbExplanation{verb, false, ReasonNoEntry, fmt.Sprintf("rule %q to %q closes %s", rl.from, rl.to, verb)}
		case inGroup:
			ve = VerbExplanation{verb, false, ReasonNoEntry, fmt.Sprintf("group %q keeps %s closed and %q is on no list", group, verb, to)}
		default:
			ve = VerbExplanation{verb, false, ReasonNoEntry, fmt.Sprintf("%q is outside group %q and on no list", to, group)}
		}
		if e.Exception != nil && (ve.Reason == ReasonDeny || ve.Reason == ReasonAllow) {
			ve.Detail += "; " + e.Exception.Detail
		}
		if got := slices.Contains(reach[verb], to); got != ve.Allowed {
			return Explanation{}, fmt.Errorf("compiled credential of %s does not match the lists: %s to %s is %s by the lists (%s) but %s by the credential",
				who, verb, to, allowedWord(ve.Allowed), ve.Reason, allowedWord(got))
		}
		e.Verbs = append(e.Verbs, ve)
	}
	return e, nil
}

// ruleFor finds the rule of group g for verb v that names address a's group: an allow rule, or failing that a close
// rule. closed is true for the close rule. It is nil when no rule names the address. An address of another owner is
// named by no rule.
func (m *model) ruleFor(g string, v Verb, a address) (r *rule, closed bool) {
	if a.owner != m.owner {
		return nil, false
	}
	var closer *rule
	for i := range m.rules {
		x := m.rules[i]
		if x.from != g || x.verb != v || !(x.to == "*" || x.to == a.groupKey()) {
			continue
		}
		if x.effect == Allow {
			return &m.rules[i], false
		}
		if closer == nil {
			closer = &m.rules[i]
		}
	}
	return closer, closer != nil
}

func allowedWord(b bool) string {
	if b {
		return "allowed"
	}
	return "refused"
}

// openSubjects are the non-agents. lines of sender's endpoint template, sorted and without repeats.
func openSubjects(c *Compiled, sender string) (OpenSubjects, error) {
	p, err := expandSender(c, sender)
	if err != nil {
		return OpenSubjects{}, err
	}
	pick := func(lines []string) []string {
		out := []string{}
		for _, l := range lines {
			if !strings.HasPrefix(l, "agents.") || isPolicySubject(l) {
				out = append(out, l)
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return OpenSubjects{Publish: pick(p.pubAllow), Subscribe: pick(p.subAllow)}, nil
}

func addrStrings(as []address) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.String()
	}
	return out
}
