package listset

import (
	"fmt"
	"slices"
	"sort"
)

// Uncovered is a group that has endpoints and is in no rule: its endpoints can neither mail nor prompt, nor be mailed or
// prompted, until the file names the group. It is a warning, never a refusal (REQ-007).
type Uncovered struct {
	// Group is the bare group name (no owner).
	Group string
	// Endpoints are the group's existing endpoints, as three-part addresses, sorted.
	Endpoints []string
}

// UncoveredGroups lists the groups of g's owner that have an endpoint and are uncovered, sorted by group. endpoints are
// the existing endpoint addresses, as LowerWithNotes takes them; an address that does not parse or whose owner is not
// g.Owner is ignored here (Lower refuses those elsewhere).
//
// A group is uncovered when no rule of effect allow (an empty effect is allow) that lists mail or prompt has the group
// as From or To, with "*" on either side matching every group, and no exception, allow or deny, has an endpoint of the
// group as From or To. A rule with only status or heartbeat verbs, or of effect close, does not cover. A rule or
// exception that does not parse is skipped. UncoveredGroups never fails.
func UncoveredGroups(g GroupFile, endpoints []string) []Uncovered {
	byGroup := map[string][]string{}
	for _, e := range endpoints {
		a, reason := parseAddress(e)
		if reason != "" || a.owner != g.Owner {
			continue
		}
		if !slices.Contains(byGroup[a.group], a.String()) {
			byGroup[a.group] = append(byGroup[a.group], a.String())
		}
	}

	covered := map[string]bool{}
	all := false // a rule names "*": every group is covered
	for _, r := range g.Rules {
		if r.Effect != "" && r.Effect != Allow {
			continue
		}
		if !slices.Contains(r.Verbs, Mail) && !slices.Contains(r.Verbs, Prompt) {
			continue
		}
		for _, side := range []string{r.From, r.To} {
			name, reason := bareGroup(g.Owner, side)
			switch {
			case reason != "":
			case name == "*":
				all = true
			default:
				covered[name] = true
			}
		}
	}
	for _, x := range g.Exceptions {
		for _, side := range []string{x.From, x.To} {
			if a, reason := parseAddress(side); reason == "" && a.owner == g.Owner {
				covered[a.group] = true
			}
		}
	}

	var out []Uncovered
	for group, eps := range byGroup {
		if all || covered[group] {
			continue
		}
		sort.Strings(eps)
		out = append(out, Uncovered{Group: group, Endpoints: eps})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Group < out[j].Group })
	return out
}

// Warning is the one-line warning for the group, for plan, apply and show.
func (u Uncovered) Warning() string {
	noun := "endpoints"
	if len(u.Endpoints) == 1 {
		noun = "endpoint"
	}
	return fmt.Sprintf("warning: group %s is in no rule: %d %s denied mail and prompt both ways", u.Group, len(u.Endpoints), noun)
}

// Detail is one line per endpoint, indented two spaces, for --detail.
func (u Uncovered) Detail() []string {
	lines := make([]string, 0, len(u.Endpoints))
	for _, e := range u.Endpoints {
		lines = append(lines, "  "+e)
	}
	return lines
}

// CreateWarning is the warning endpoint create prints for the new endpoint of this group.
func (u Uncovered) CreateWarning(endpoint string) string {
	return fmt.Sprintf("warning: group %s is in no rule: %s can neither mail nor prompt, nor be mailed or prompted", u.Group, endpoint)
}

// CreateHint is the hint endpoint create prints after CreateWarning: a rule that lets the group mail other. An empty
// other is written as the placeholder GROUP.
func (u Uncovered) CreateHint(other string) string {
	if other == "" {
		other = "GROUP"
	}
	return fmt.Sprintf(`hint: to let it work, add to "rules" in the policy file: { "verbs": ["mail"], "from": %q, "to": %q }`, u.Group, other)
}
