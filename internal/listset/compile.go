package listset

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/store"
)

// Compile output: one scoped signing key and one FULL permission template for every sender (REQ-001: there are no
// tags and no group templates; REQ-004: narrowing is a change of the sender's template).
//
// Every line of a template is a literal: the sender's name and flat key are written out, and the user JWT carries
// no tag. A deny line comes from a deny rule (a wildcard line, agents.<verb>.<owner>.<to>.*) or from a deny exception
// (a literal address). A deny beats an allow in NATS, so it takes an address away from a wildcard allow line.

// EndpointTemplate is the full permission template on the scoped signing key of one endpoint.
type EndpointTemplate struct {
	// Sender is the three-part address.
	Sender string
	// Name is the JWT name claim, the sender's instance part.
	Name        string
	Permissions jwt.Permissions
}

// Compiled is the output of Compile: one template per sender.
type Compiled struct {
	Owner     string
	Endpoints []EndpointTemplate // sorted by Sender
}

// Compile validates ls, derives one template per sender and checks its own output with Check. On any error it
// returns nil and the error: a *ValidationError, or a *CheckError.
//
// A change to Compile keeps the digest of what it compiled before (DigestCompiled): the digest of the compiled output
// is what a generation signs, and an apply refuses a stored list set that no longer digests to it, with no command to
// re-record it. TestCompiledDigestsOfTheCorpusArePinned holds every corpus case to that.
func Compile(ls ListSet) (*Compiled, error) {
	m, err := validate(ls)
	if err != nil {
		return nil, err
	}
	c := build(m)
	if err := Check(ls, c); err != nil {
		return nil, err
	}
	return c, nil
}

// build derives the endpoint templates of a validated model. It does not check them; DryRun uses it to collect the
// refusals of Check and SizeCheck together.
func build(m *model) *Compiled {
	c := &Compiled{Owner: m.owner}
	for _, s := range m.senders { // m.senders is sorted by address
		c.Endpoints = append(c.Endpoints, EndpointTemplate{
			Sender:      s.addr.String(),
			Name:        s.addr.instance,
			Permissions: endpointTemplate(m, s),
		})
	}
	return c
}

// endpointTemplate builds the template of one sender. The lines keep a stable order: shared, rules, exceptions, fixed; the deny lines of the rules come before those of the exceptions.
func endpointTemplate(m *model, s sender) jwt.Permissions {
	g := s.addr.groupKey()
	var pub, sub, pubDeny, subDeny []string
	pub = addUnique(pub, sharedLines(m, g, Mail, Prompt, Status)...)
	sub = addUnique(sub, sharedLines(m, g, Heartbeat)...)
	for _, v := range []Verb{Mail, Prompt, Status} {
		pub = addUnique(pub, m.ruleLines(g, v)...)
	}
	sub = addUnique(sub, m.ruleLines(g, Heartbeat)...)
	rdPub, rdSub := m.ruleDenyLines(g)
	pubDeny = addUnique(pubDeny, rdPub...)
	subDeny = addUnique(subDeny, rdSub...)
	a, d := exceptionLines(m, s)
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

// lineSet is publish and subscribe lines.
type lineSet struct{ pub, sub []string }

// exceptionLines are the exception lines of sender s (kept apart from the rule lines): for each allow entry a
// literal allow line, for each deny entry a literal deny line, for the verbs an exception acts on (m.exceptionVerb:
// mail and prompt under a policy, every verb without rules). The allow line of a verb is a publish line, or the
// subscribe line for heartbeat. A deny line exists only for a verb the sender's group shares or a rule allows: a closed
// verb has no line to take an address from.
func exceptionLines(m *model, s sender) (allow, deny lineSet) {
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

// PolicySubject is the subject of the policy responder of owner: "agents.policy.<owner>". Every sender may publish
// to it, so `mash policy show` and `mash policy explain` can ask it; the answer returns on the sender's own _INBOX
// prefix. It has three tokens, so it is no address subject and no reach.
func PolicySubject(owner string) string { return "agents.policy." + owner }

// fixedPub is the part of a sender's publish allow list that names only the sender itself and the shared plumbing:
// its heartbeat, replies, the service API, and the JetStream and KV subjects of its own inbox, the directory and its
// lease, and the owner's policy responder. hb is the sender's own heartbeat subject, policy the responder's subject and
// flat its flat key (owner_group_instance). owner is the sender's SAP owner: replies are bound to _INBOX.<owner>.>, as
// internal/admin binds them to it. The lines and their order are those of internal/admin fixedPubKeyed (the unexported
// source). It never names another address's inbox, stream or consumer (REQ-001).
func fixedPub(hb, policy, owner, flat string) []string {
	inbox := "inbox-" + flat
	dir := "KV_" + store.DirectoryBucket
	lease := "KV_" + store.LeaseBucket
	return []string{
		hb,
		policy,
		"_INBOX." + owner + ".>", // replies (SAP prompt chunks, $SRV answers) go to inboxes of its own SAP owner only (the owner here)
		"$SRV.>",
		"$JS.API.INFO",
		"$JS.API.STREAM.INFO." + inbox,
		"$JS.API.CONSUMER.INFO." + inbox + "." + store.Consumer,
		"$JS.API.CONSUMER.MSG.NEXT." + inbox + "." + store.Consumer,
		"$JS.ACK." + inbox + "." + store.Consumer + ".>",
		"$JS.API.DIRECT.GET." + inbox,
		"$JS.API.DIRECT.GET." + inbox + ".>",
		"$JS.API.STREAM.INFO." + dir,
		"$JS.API.DIRECT.GET." + dir + ".>",
		"$JS.API.STREAM.INFO." + lease,
		"$KV." + store.LeaseBucket + "." + flat,
		"$JS.API.DIRECT.GET." + lease + ".$KV." + store.LeaseBucket + "." + flat,
	}
}

// Check refuses compiled endpoints that would not enforce ls exactly (REQ-006, AT-004). It applies the reach rules to
// every sender (checkSender): what the sender's template reaches, per verb, must equal what the lists give (the owner
// line on shared verbs, plus the group rules, plus the allow list, minus the deny list), over every address the list
// set names plus probes (another instance in each group, another group of the owner, another owner). It refuses
// besides a template line that carries a {{...}} mustache, an endpoint that has no entry, appears twice or is no
// sender, a Name that is not the sender's instance part, and any line outside the fixed set and the agents. subjects
// the lists give.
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
	known := map[string]bool{}
	for _, s := range m.senders {
		known[s.addr.String()] = true
	}
	entries := map[string]EndpointTemplate{}
	for _, e := range c.Endpoints {
		if !known[e.Sender] {
			bad("endpoint "+quote(e.Sender), "is not a sender of the list set")
			continue
		}
		if _, dup := entries[e.Sender]; dup {
			bad("endpoint "+quote(e.Sender), "appears twice")
			continue
		}
		entries[e.Sender] = e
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
					bad(who, "line %q: an endpoint template has no template functions", line)
					templated = true
				}
			}
		}
		// A deny line is a deny rule's or a deny exception's. A rule's line may carry a wildcard (REQ-003); an exception's
		// never does (REQ-015). The allow lines are judged by checkSender, which knows the wildcard lines a rule or the
		// owner line gives.
		rulePub, ruleSub := m.ruleDenyLines(s.addr.groupKey())
		_, wantDeny := exceptionLines(m, s)
		for _, dl := range []struct{ got, rule, exc []string }{
			{e.Permissions.Pub.Deny, rulePub, wantDeny.pub},
			{e.Permissions.Sub.Deny, ruleSub, wantDeny.sub},
		} {
			for _, line := range dl.got {
				switch {
				case slices.Contains(dl.rule, line):
				case strings.ContainsAny(line, "*>"):
					bad(who, "deny line %q: an exception line never carries a wildcard", line)
				case !slices.Contains(dl.exc, line):
					bad(who, "deny line %q: not from a deny exception or a deny rule of this sender", line)
				}
			}
		}
		if templated {
			continue
		}
		m.checkSender(s, expandPermissions(e.Permissions), universe, bad)
	}

	if len(ps) > 0 {
		return &CheckError{Problems: ps}
	}
	return nil
}

// ReachOf returns, for sender in c, the addresses of universe it reaches per verb through its endpoint template, the
// way nats-server does it: the simulation behind DryRun. Each slice is sorted. It is an error for c to have no
// endpoint for sender.
func ReachOf(c *Compiled, sender string, universe []string) (map[Verb][]string, error) {
	return reachOver(c, sender, universe)
}
