package listset

import (
	"fmt"
	"slices"
	"strings"
)

// TemplateChangeError is returned by EndpointJoin when adding an endpoint would change the template of an endpoint that
// already exists. REQ-010: creating an endpoint changes no other template; a change to existing endpoints is an apply.
type TemplateChangeError struct {
	// Endpoints are the existing endpoints whose template would differ, as three-part addresses, sorted.
	Endpoints []string
}

func (e *TemplateChangeError) Error() string {
	return "adding the endpoint would change the template of " + strings.Join(e.Endpoints, ", ") +
		": a template change is an apply, not an endpoint create"
}

// EndpointJoinResult is what EndpointJoin returns on success.
type EndpointJoinResult struct {
	// Template is the new endpoint's template.
	Template EndpointTemplate
	// ListSet is the lowered list set Next was compiled from (Base 0: the caller sets the base it stores it at).
	ListSet ListSet
	// Next is the full compiled policy with the new endpoint added; every other template equals the one in force.
	Next *Compiled
	// Uncovered are the groups, with the new endpoint counted, that the file's rules and exceptions do not cover
	// (REQ-007): a warning for the caller, never a refusal.
	Uncovered []Uncovered
}

// EndpointJoin lowers and compiles gf with endpoints plus sender and returns the template of sender, the full new
// Compiled and the uncovered groups. endpoints are every existing endpoint address of the owner, flat, as
// LowerWithNotes takes them; sender is the new endpoint's address and must not be among them. It refuses with
// *TemplateChangeError when the template of any endpoint in inForce would differ in the new compile (compared with the
// encoding DigestCompiled uses). A nil inForce compares nothing. A bad sender, a sender of another owner, a sender
// already present and any lowering or compile refusal are errors.
func EndpointJoin(gf GroupFile, endpoints []string, sender string, inForce *Compiled) (EndpointJoinResult, error) {
	a, reason := parseAddress(sender)
	switch {
	case reason != "":
		return EndpointJoinResult{}, fmt.Errorf("endpoint %q: %s", sender, reason)
	case a.owner != gf.Owner:
		return EndpointJoinResult{}, fmt.Errorf("endpoint %q: owner %q is not the file's owner %q", sender, a.owner, gf.Owner)
	}
	sender = a.String()
	if slices.Contains(endpoints, sender) {
		return EndpointJoinResult{}, fmt.Errorf("endpoint %q already exists", sender)
	}
	all := append(slices.Clone(endpoints), sender)
	ls, err := Lower(gf, all)
	if err != nil {
		return EndpointJoinResult{}, err
	}
	next, err := Compile(ls)
	if err != nil {
		return EndpointJoinResult{}, err
	}
	var res EndpointJoinResult
	found := false
	newBy := map[string]EndpointTemplate{}
	for _, ep := range next.Endpoints {
		newBy[ep.Sender] = ep
		if ep.Sender == sender {
			res.Template, found = ep, true
		}
	}
	if !found {
		return EndpointJoinResult{}, fmt.Errorf("endpoint %q: no template was compiled", sender)
	}
	if inForce != nil {
		var changed []string
		for _, old := range inForce.Endpoints {
			if old.Sender == sender {
				return EndpointJoinResult{}, fmt.Errorf("endpoint %q already has a template in force", sender)
			}
			if n, ok := newBy[old.Sender]; ok && encEndpoint(n) != encEndpoint(old) {
				changed = append(changed, old.Sender)
			}
		}
		if len(changed) > 0 {
			slices.Sort(changed)
			return EndpointJoinResult{}, &TemplateChangeError{Endpoints: changed}
		}
	}
	res.ListSet, res.Next = ls, next
	res.Uncovered = UncoveredGroups(gf, all)
	return res, nil
}
