package policycheck

import (
	"slices"
	"strings"

	"github.com/bogworks/mash/internal/listset"
)

// Line is one NATS permission line a policy compiles to.
type Line struct {
	Dir     string `json:"dir"`    // "pub" or "sub"
	Effect  string `json:"effect"` // "allow" or "deny"
	Subject string `json:"subject"`
}

// GroupLines are the policy lines every endpoint of Group gets from the rules.
type GroupLines struct {
	Group string `json:"group"`
	Lines []Line `json:"lines"`
}

// EndpointLines are the policy lines of one endpoint. StandIn is true for the placeholder Check uses for a group the
// file names but gives no endpoint to; it is no real address.
type EndpointLines struct {
	Address string `json:"address"`
	StandIn bool   `json:"stand_in,omitempty"`
	Lines   []Line `json:"lines"`
	// Own is the part of Lines that is not in the group's lines: what only this endpoint has (its exceptions).
	Own []Line `json:"-"`
}

// Lowering is what the engine compiled a valid file to, for the endpoints the file names (see endpoints in lower.go),
// without each endpoint's fixed lines. A line is fixed when it is no agents.<verb> line (the _INBOX, $SRV, $JS and $KV
// plumbing), or it is one the template writes the same for every endpoint of the owner: the endpoint's own heartbeat
// on publish, its own prompt and status on subscribe, the owner's policy responder, and the two defaults (status and
// heartbeat allowed owner-wide, unless a rule denies them). Every other line comes from a rule or an exception.
type Lowering struct {
	// File is the policy file as the engine reads it, for a caller that lowers it again against real endpoints.
	File     listset.GroupFile
	Compiled *listset.Compiled
	// Groups are the lines the rules give, in group order; a group with none is left out.
	Groups []GroupLines
	// Endpoints are all endpoints, sorted by address.
	Endpoints []EndpointLines
	// Uncovered are the groups with an endpoint that are in no rule. The endpoints are the real ones the file names, so
	// a file read alone seldom has one: an exception names an endpoint of its group.
	Uncovered []listset.Uncovered
	// Rules and Exceptions are the position and note of each entry of the file, in file order (see EntryPositions).
	Rules, Exceptions []EntryPos
}

func (c *checker) lowering() *Lowering {
	l := &Lowering{File: c.g, Compiled: c.comp, Groups: []GroupLines{}, Endpoints: []EndpointLines{}, Uncovered: []listset.Uncovered{}}
	l.Rules, l.Exceptions = c.positions()
	var named []string
	for _, a := range c.endpointList {
		if !c.standIn[a] {
			named = append(named, a)
		}
	}
	if u := listset.UncoveredGroups(c.g, named); u != nil {
		l.Uncovered = u
	}

	// What the rules give alone: the same list set without its exceptions. Lines of a template not in it are the
	// endpoint's own.
	ruleOnly := map[string][]Line{} // by group
	rg := c.g
	rg.Exceptions = nil
	if ls, err := listset.Lower(rg, c.endpointList); err == nil {
		if rc, err := listset.Compile(ls); err == nil {
			for _, e := range rc.Endpoints {
				ruleOnly[groupOf(e.Sender)] = policyLines(e)
			}
		}
	}
	groups := make([]string, 0, len(ruleOnly))
	for g := range ruleOnly {
		groups = append(groups, g)
	}
	slices.Sort(groups)
	for _, g := range groups {
		if len(ruleOnly[g]) > 0 {
			l.Groups = append(l.Groups, GroupLines{Group: g, Lines: ruleOnly[g]})
		}
	}
	for _, e := range c.comp.Endpoints {
		ls := policyLines(e)
		el := EndpointLines{Address: e.Sender, StandIn: c.standIn[e.Sender], Lines: ls, Own: []Line{}}
		for _, x := range ls {
			if !slices.Contains(ruleOnly[groupOf(e.Sender)], x) {
				el.Own = append(el.Own, x)
			}
		}
		l.Endpoints = append(l.Endpoints, el)
	}
	return l
}

// groupOf is the group of a three-part address.
func groupOf(addr string) string {
	p := strings.Split(addr, ".")
	if len(p) != 3 {
		return ""
	}
	return p[1]
}

// policyLines are the lines of e's template that come from the policy, in the order pub allow, pub deny, sub allow,
// sub deny.
func policyLines(e listset.EndpointTemplate) []Line {
	owner, _, _ := strings.Cut(e.Sender, ".")
	fixed := map[string]bool{
		"pub agents.hb." + e.Sender:           true,
		"pub agents.policy." + owner:          true,
		"pub agents.status." + owner + ".*.*": true, // the defaults: status and heartbeat are allowed owner-wide
		"sub agents.hb." + owner + ".*.*":     true,
		"sub agents.prompt." + e.Sender:       true,
		"sub agents.status." + e.Sender:       true,
	}
	out := []Line{}
	for _, s := range []struct {
		dir, effect string
		subjects    []string
	}{
		{"pub", "allow", e.Permissions.Pub.Allow},
		{"pub", "deny", e.Permissions.Pub.Deny},
		{"sub", "allow", e.Permissions.Sub.Allow},
		{"sub", "deny", e.Permissions.Sub.Deny},
	} {
		for _, subj := range s.subjects {
			if !strings.HasPrefix(subj, "agents.") || (s.effect == "allow" && fixed[s.dir+" "+subj]) {
				continue
			}
			out = append(out, Line{Dir: s.dir, Effect: s.effect, Subject: subj})
		}
	}
	return out
}
