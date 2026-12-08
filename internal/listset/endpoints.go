package listset

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nats-io/jwt/v2"
)

// Per-endpoint compile path (PR-A of the policy work).
//
// CompileEndpoints gives every sender its own scoped signing key and one FULL permission template: every line is a
// literal (the sender's name and flat key included), and the user JWT carries no tag. There is no {{name()}}, no
// {{tag()}}, no {{account-tag()}}, no deny sentinel and no deny key; a deny line exists only for a deny exception, and a
// deny beats an allow in NATS, so it can take an address away from a wildcard rule line.
//
// This path sits beside the group-template path (Compile, Check, Compiled, template and the tag lines), which stays
// untouched for now; a later PR replaces that path with this one and removes it. It is not wired anywhere and has no
// command. CheckEndpoints enforces the same reach rules as Check: both call checkSender.

// EndpointTemplate is the full permission template on the scoped signing key of one endpoint.
type EndpointTemplate struct {
	// Sender is the three-part address.
	Sender string
	// Name is the JWT name claim, the sender's instance part.
	Name        string
	Permissions jwt.Permissions
}

// CompiledEndpoints is the output of CompileEndpoints: one template per sender.
type CompiledEndpoints struct {
	Owner     string
	Endpoints []EndpointTemplate // sorted by Sender
}

// CompileEndpoints validates ls, derives one template per sender and checks its own output with CheckEndpoints. On any
// error it returns nil and the error: a *ValidationError, or a *CheckError.
func CompileEndpoints(ls ListSet) (*CompiledEndpoints, error) {
	m, err := validate(ls)
	if err != nil {
		return nil, err
	}
	c := buildEndpoints(m)
	if err := CheckEndpoints(ls, c); err != nil {
		return nil, err
	}
	return c, nil
}

// buildEndpoints derives the endpoint templates of a validated model. It does not check them.
func buildEndpoints(m *model) *CompiledEndpoints {
	c := &CompiledEndpoints{Owner: m.owner}
	for _, s := range m.senders { // m.senders is sorted by address
		c.Endpoints = append(c.Endpoints, EndpointTemplate{
			Sender:      s.addr.String(),
			Name:        s.addr.instance,
			Permissions: endpointTemplate(m, s),
		})
	}
	return c
}

// endpointTemplate builds the template of one sender. The lines keep a stable order: shared, rules, exceptions, fixed.
func endpointTemplate(m *model, s sender) jwt.Permissions {
	g := s.addr.groupKey()
	var pub, sub, pubDeny, subDeny []string
	pub = addUnique(pub, sharedLines(m, g, Mail, Prompt, Status)...)
	sub = addUnique(sub, sharedLines(m, g, Heartbeat)...)
	for _, v := range []Verb{Mail, Prompt, Status} {
		pub = addUnique(pub, endpointRuleLines(m, g, v)...)
	}
	sub = addUnique(sub, endpointRuleLines(m, g, Heartbeat)...)
	a, d := endpointExceptionLines(m, s)
	pub = addUnique(pub, a.pub...)
	sub = addUnique(sub, a.sub...)
	pubDeny = addUnique(pubDeny, d.pub...)
	subDeny = addUnique(subDeny, d.sub...)

	fp, fs := endpointFixedLines(s)
	pub = addUnique(pub, fp...)
	sub = addUnique(sub, fs...)

	var p jwt.Permissions
	p.Pub.Allow.Add(pub...)
	p.Pub.Deny.Add(pubDeny...)
	p.Sub.Allow.Add(sub...)
	p.Sub.Deny.Add(subDeny...)
	return p
}

// addUnique appends the lines not already in list, keeping order.
func addUnique(list []string, lines ...string) []string {
	for _, l := range lines {
		if !slices.Contains(list, l) {
			list = append(list, l)
		}
	}
	return list
}

// sharedLines are the owner lines of group g for the shared verbs among vs: agents.<verb>.<owner>.<group>.*.
func sharedLines(m *model, g string, vs ...Verb) []string {
	var out []string
	for _, v := range vs {
		if m.shared(g, v) {
			out = append(out, "agents."+v.subject()+"."+g+".*")
		}
	}
	return out
}

// endpointRuleLines are the lines the group rules of the FROM group give for verb v: the literal wildcard lines
// agents.<verb>.<owner>.<to group>.* (a publish line, or a subscribe line for heartbeat). It is the same lowering any
// template uses, group or endpoint.
func endpointRuleLines(m *model, group string, v Verb) []string {
	return m.ruleLines(group, v)
}

// lineSet is publish and subscribe lines.
type lineSet struct{ pub, sub []string }

// endpointExceptionLines are the exception lines of sender s (kept apart from the rule lines): for each allow entry a
// literal allow line, for each deny entry a literal deny line, for the verbs an exception acts on (m.exceptionVerb:
// mail and prompt under a policy, every verb without rules). The allow line of a verb is a publish line, or the
// subscribe line for heartbeat. A deny line exists only for a verb the sender's group shares or a rule allows: a closed
// verb has no line to take an address from.
func endpointExceptionLines(m *model, s sender) (allow, deny lineSet) {
	g := s.addr.groupKey()
	for _, v := range Verbs {
		if !m.exceptionVerb(v) {
			continue
		}
		for _, a := range s.allow {
			l := subj(a.String(), v)
			if v == Heartbeat {
				allow.sub = append(allow.sub, l)
			} else {
				allow.pub = append(allow.pub, l)
			}
		}
		if !m.shared(g, v) && len(m.ruleAllows(g, v)) == 0 {
			continue
		}
		for _, d := range s.deny {
			l := subj(d.String(), v)
			if v == Heartbeat {
				deny.sub = append(deny.sub, l)
			} else {
				deny.pub = append(deny.pub, l)
			}
		}
	}
	return allow, deny
}

// endpointFixedLines are the fixed lines of s with its literal name and flat key: the shared plumbing and the sender's
// own heartbeat, inbox, prompt and status subjects.
func endpointFixedLines(s sender) (pub, sub []string) {
	owner := s.addr.owner
	flat := owner + "_" + s.addr.group + "_" + s.addr.instance
	own := s.addr.String()
	pub = fixedPub(subj(own, Heartbeat), PolicySubject(owner), owner, flat)
	sub = []string{
		"_INBOX." + owner + "." + flat + ".>",
		subj(own, Prompt),
		subj(own, Status),
		"$SRV.>",
	}
	return pub, sub
}

// CheckEndpoints refuses compiled endpoints that would not enforce ls exactly. It applies the rules of Check to every
// sender (checkSender, one code path), with the sender's template expanded without tags, and refuses besides a template
// line that carries a {{...}} function, an endpoint that has no entry, appears twice or is no sender, and a Name that is
// not the sender's instance part.
//
// A list set that fails Validate is returned as its *ValidationError. Otherwise the error is a *CheckError.
func CheckEndpoints(ls ListSet, c *CompiledEndpoints) error {
	m, err := validate(ls)
	if err != nil {
		return err
	}
	if c == nil {
		return &CheckError{Problems: []Problem{{"compiled endpoints", "is nil"}}}
	}
	var ps []Problem
	bad := func(entry, format string, a ...any) { ps = append(ps, Problem{entry, fmt.Sprintf(format, a...)}) }

	if c.Owner != m.owner {
		bad("compiled owner "+quote(c.Owner), "is not the list set's owner %q", m.owner)
	}
	known := map[string]bool{}
	for _, s := range m.senders {
		known[s.addr.String()] = true
	}
	entries := map[string]EndpointTemplate{}
	for _, e := range c.Endpoints {
		switch {
		case !known[e.Sender]:
			bad("endpoint "+quote(e.Sender), "is not a sender of the list set")
		default:
			if _, dup := entries[e.Sender]; dup {
				bad("endpoint "+quote(e.Sender), "appears twice")
				continue
			}
			entries[e.Sender] = e
		}
	}

	universe := universeOf(m)
	for _, s := range m.senders {
		who := "sender " + s.addr.String()
		e, ok := entries[s.addr.String()]
		if !ok {
			bad(who, "has no endpoint template")
			continue
		}
		if e.Name != s.addr.instance {
			bad(who, "endpoint name %q is not the sender's instance part %q", e.Name, s.addr.instance)
		}
		templated := false
		for _, l := range [][]string{e.Permissions.Pub.Allow, e.Permissions.Pub.Deny, e.Permissions.Sub.Allow, e.Permissions.Sub.Deny} {
			for _, line := range l {
				if strings.Contains(line, "{{") {
					bad(who, "line %q: a per-endpoint template has no template functions", line)
					templated = true
				}
			}
		}
		// A deny line is only ever an exception's, and an exception line carries no wildcard (REQ-015). The allow lines
		// are judged by checkSender, which knows the wildcard lines a rule or the owner line gives.
		for _, l := range [][]string{e.Permissions.Pub.Deny, e.Permissions.Sub.Deny} {
			for _, line := range l {
				if strings.ContainsAny(line, "*>") {
					bad(who, "deny line %q: an exception line never carries a wildcard", line)
				}
			}
		}
		// Every deny line must be one the sender's deny exceptions produce, by the same function the compile uses.
		_, wantDeny := endpointExceptionLines(m, s)
		for _, dl := range []struct{ got, want []string }{{e.Permissions.Pub.Deny, wantDeny.pub}, {e.Permissions.Sub.Deny, wantDeny.sub}} {
			for _, line := range dl.got {
				if !slices.Contains(dl.want, line) {
					bad(who, "deny line %q: not from a deny exception of this sender", line)
				}
			}
		}
		if templated {
			continue
		}
		p, err := expandPermissions(e.Permissions, e.Name, nil)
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

// ReachOfEndpoint returns, for sender in c, the addresses of universe it reaches per verb through its endpoint
// template, the way nats-server does it (the same simulation as ReachOf). Each slice is sorted. It is an error for c
// to have no template for sender.
func ReachOfEndpoint(c *CompiledEndpoints, sender string, universe []string) (map[Verb][]string, error) {
	i := slices.IndexFunc(c.Endpoints, func(e EndpointTemplate) bool { return e.Sender == sender })
	if i < 0 {
		return nil, fmt.Errorf("no endpoint %s", sender)
	}
	e := c.Endpoints[i]
	p, err := expandPermissions(e.Permissions, e.Name, nil)
	if err != nil {
		return nil, err
	}
	return reachExpanded(p, universe), nil
}
