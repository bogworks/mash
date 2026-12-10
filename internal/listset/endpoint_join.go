package listset

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// TemplateChangeError is returned by EndpointJoin when adding an endpoint would change the template of an endpoint that
// already exists, and by EndpointLeave when removing one would change the template of one that stays. REQ-010: creating
// or deleting an endpoint changes no other template; a change to existing endpoints is an apply.
type TemplateChangeError struct {
	// Endpoints are the existing endpoints whose template would differ, as three-part addresses, sorted.
	Endpoints []string
	// Leave is true when the change was an endpoint leaving, false when one was joining.
	Leave bool
}

func (e *TemplateChangeError) Error() string {
	verb := "adding"
	if e.Leave {
		verb = "removing"
	}
	return verb + " the endpoint would change the template of " + strings.Join(e.Endpoints, ", ") +
		": a template change is an apply, not an endpoint create or delete"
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
	ls, next, newBy, err := compileEndpoints(gf, all)
	if err != nil {
		return EndpointJoinResult{}, err
	}
	var res EndpointJoinResult
	var found bool
	if res.Template, found = newBy[sender]; !found {
		return EndpointJoinResult{}, fmt.Errorf("endpoint %q: no template was compiled", sender)
	}
	if inForce != nil {
		for _, old := range inForce.Endpoints {
			if old.Sender == sender {
				return EndpointJoinResult{}, fmt.Errorf("endpoint %q already has a template in force", sender)
			}
		}
		if err := changedTemplates(inForce, newBy, sender); err != nil {
			return EndpointJoinResult{}, err
		}
	}
	res.ListSet, res.Next = ls, next
	res.Uncovered = UncoveredGroups(gf, all)
	return res, nil
}

// compileEndpoints lowers and compiles gf with endpoints and indexes the compiled templates by sender.
func compileEndpoints(gf GroupFile, endpoints []string) (ListSet, *Compiled, map[string]EndpointTemplate, error) {
	ls, err := Lower(gf, endpoints)
	if err != nil {
		return ListSet{}, nil, nil, err
	}
	next, err := Compile(ls)
	if err != nil {
		return ListSet{}, nil, nil, err
	}
	by := map[string]EndpointTemplate{}
	for _, ep := range next.Endpoints {
		by[ep.Sender] = ep
	}
	return ls, next, by, nil
}

// changedTemplates returns a *TemplateChangeError naming every endpoint of inForce, except skip, whose template in by
// differs (compared with the encoding DigestCompiled uses). It returns nil when none differs.
func changedTemplates(inForce *Compiled, by map[string]EndpointTemplate, skip string) error {
	var changed []string
	for _, old := range inForce.Endpoints {
		if old.Sender == skip {
			continue
		}
		if n, ok := by[old.Sender]; ok && encEndpoint(n) != encEndpoint(old) {
			changed = append(changed, old.Sender)
		}
	}
	if len(changed) > 0 {
		slices.Sort(changed)
		return &TemplateChangeError{Endpoints: changed}
	}
	return nil
}

// EndpointLeaveResult is what EndpointLeave returns on success.
type EndpointLeaveResult struct {
	// Absent is true when sender was not among the endpoints: nothing leaves, and ListSet and Next are for endpoints as given.
	Absent bool
	// ListSet is the lowered list set Next was compiled from, without sender (Base 0).
	ListSet ListSet
	// Next is the full compiled policy without sender; every remaining template equals the one in force.
	Next *Compiled
}

// EndpointLeave is the inverse of EndpointJoin: it lowers and compiles gf with endpoints minus sender. It refuses with
// *TemplateChangeError when the template of any remaining endpoint in inForce would differ: removing one endpoint
// changes no other template. A sender not among endpoints (a rerun) returns Absent with the list set of endpoints
// unchanged and no error. A nil inForce compares nothing. A bad sender, a sender of another owner and any lowering or
// compile refusal are errors.
func EndpointLeave(gf GroupFile, endpoints []string, sender string, inForce *Compiled) (EndpointLeaveResult, error) {
	a, reason := parseAddress(sender)
	switch {
	case reason != "":
		return EndpointLeaveResult{}, fmt.Errorf("endpoint %q: %s", sender, reason)
	case a.owner != gf.Owner:
		return EndpointLeaveResult{}, fmt.Errorf("endpoint %q: owner %q is not the file's owner %q", sender, a.owner, gf.Owner)
	}
	sender = a.String()
	res := EndpointLeaveResult{Absent: !slices.Contains(endpoints, sender)}
	rest := slices.DeleteFunc(slices.Clone(endpoints), func(e string) bool { return e == sender })
	ls, next, newBy, err := compileEndpoints(gf, rest)
	if err != nil {
		return EndpointLeaveResult{}, err
	}
	if inForce != nil && !res.Absent {
		if err := changedTemplates(inForce, newBy, sender); err != nil {
			var tc *TemplateChangeError
			if errors.As(err, &tc) {
				tc.Leave = true
			}
			return EndpointLeaveResult{}, err
		}
	}
	res.ListSet, res.Next = ls, next
	return res, nil
}
