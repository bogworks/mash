package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// StaleListingError: the list set of an apply lacks endpoints that are in force and still in the directory, so they
// were created after the endpoints were listed. Nothing was pushed.
type StaleListingError struct{ Endpoints []string }

func (e *StaleListingError) Error() string {
	return fmt.Sprintf("%s was created while this apply was being planned; nothing was changed", strings.Join(e.Endpoints, ", "))
}

// listingFence is the BeforeWrite hook of an apply of target. It runs under the ledger lock, which a create holds until
// the directory lists its endpoint, and refuses the push with a *StaleListingError.
func listingFence(ledger policyapply.DetailLedger, list func(context.Context) ([]string, error), target listset.ListSet) func(context.Context, string) error {
	return func(ctx context.Context, what string) error {
		if what != policyapply.FencePush {
			return nil
		}
		inForce, ok, err := ledger.InForceListSet()
		if err != nil || !ok {
			return err // no list set in force: there is no policy, and no create runs without one
		}
		old, err := listset.Compile(inForce)
		if err != nil {
			return err
		}
		next, err := listset.Compile(target)
		if err != nil {
			return err
		}
		var dropped []string
		for _, e := range old.Endpoints {
			if !slices.ContainsFunc(next.Endpoints, func(n listset.EndpointTemplate) bool { return n.Sender == e.Sender }) {
				dropped = append(dropped, e.Sender)
			}
		}
		if len(dropped) == 0 {
			return nil
		}
		listed, err := list(ctx)
		if err != nil {
			return fmt.Errorf("cannot read the endpoints: %w", err)
		}
		dropped = slices.DeleteFunc(dropped, func(s string) bool { return !slices.Contains(listed, s) })
		if len(dropped) > 0 {
			return &StaleListingError{Endpoints: dropped}
		}
		return nil
	}
}
