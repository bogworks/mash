package engine

import (
	"context"
	"slices"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
)

// EndpointSource is what Unbound reads: the directory records and the issue record, one read each. *admin.Admin is one.
type EndpointSource interface {
	List(ctx context.Context) ([]store.Record, []admin.BadRecord, error)
	Issued(ctx context.Context) ([]store.Issued, bool, error)
}

// Unbound names the endpoints of owner that a policy does not bind (REQ-010, #2307), sorted by name. An endpoint is
// unbound when its current user key has no live issue record, or its live record has generation 0 and not the
// store.TagResigned tag: it was issued before any policy and not re-signed by the migration. An endpoint created or
// reissued under a policy has a generation above 0, and a migrated one carries the tag, so neither is named. A revoked
// key is not live, and another owner's endpoint is not counted.
func Unbound(ctx context.Context, src EndpointSource, owner string) ([]string, error) {
	recs, _, err := src.List(ctx)
	if err != nil {
		return nil, err
	}
	issued, _, err := src.Issued(ctx)
	if err != nil {
		return nil, err
	}
	live := make(map[string]store.Issued, len(issued))
	for _, i := range issued {
		if i.RevokedAt == "" {
			live[i.PublicKey] = i
		}
	}
	var out []string
	for _, r := range recs {
		if r.Owner != owner {
			continue
		}
		i, ok := live[r.User]
		if ok && (i.Generation > 0 || slices.Contains(i.Tags, store.TagResigned)) {
			continue
		}
		a, err := r.Address()
		if err != nil {
			continue
		}
		out = append(out, a.String())
	}
	slices.Sort(out)
	return out, nil
}
