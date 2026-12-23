package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// StaleListingError: the list set of an apply no longer matches the directory. Endpoints are those it lacks that were
// created after the endpoints were listed; Deleted are those it names that were deleted since. Nothing was pushed.
type StaleListingError struct{ Endpoints, Deleted []string }

func (e *StaleListingError) Error() string {
	names, what := e.Endpoints, "created"
	if len(names) == 0 {
		names, what = e.Deleted, "deleted"
	}
	return fmt.Sprintf("%s was %s while this apply was being planned; nothing was changed", strings.Join(names, ", "), what)
}

// listingFence is the BeforeWrite hook of an apply of target. It runs under the ledger lock, which a create and a delete
// hold until the directory shows what they did, and refuses the push with a *StaleListingError when the push would
// restore a deleted endpoint, or leave out a created one.
func listingFence(ledger policyapply.DetailLedger, list func(context.Context) ([]string, error), target listset.ListSet) func(context.Context, string) error {
	return func(ctx context.Context, what string) error {
		if what != policyapply.FencePush {
			return nil
		}
		next, err := listset.Compile(target)
		if err != nil {
			return err
		}
		var named []string
		for _, e := range next.Endpoints {
			named = append(named, e.Sender)
		}
		listed, err := list(ctx)
		if err != nil {
			return fmt.Errorf("cannot read the endpoints: %w", err)
		}
		gone := slices.DeleteFunc(slices.Clone(named), func(s string) bool { return slices.Contains(listed, s) })
		// The created ones: with no list set in force (the first apply), every endpoint the directory lists belongs in
		// the target. With one, those in force and still listed do; one that only the directory lists stays as it is.
		must := listed
		inForce, ok, err := ledger.InForceListSet()
		if err != nil {
			return err
		}
		if ok {
			old, err := listset.Compile(inForce)
			if err != nil {
				return err
			}
			must = nil
			for _, e := range old.Endpoints {
				if slices.Contains(listed, e.Sender) {
					must = append(must, e.Sender)
				}
			}
		}
		created := slices.DeleteFunc(slices.Clone(must), func(s string) bool { return slices.Contains(named, s) })
		if len(created) > 0 || len(gone) > 0 {
			return &StaleListingError{Endpoints: created, Deleted: gone}
		}
		return nil
	}
}
