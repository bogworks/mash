package engine

import (
	"context"
	"slices"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
)

// EndpointSource is what Unbound reads: the directory records, the issue record and the account's revocations, one read
// each. *admin.Admin is the first two; Revocations is what the account record holds, user public key to the Unix time
// it is revoked at.
type EndpointSource interface {
	List(ctx context.Context) ([]store.Record, []admin.BadRecord, error)
	Issued(ctx context.Context) ([]store.Issued, bool, error)
	Revocations(ctx context.Context) (map[string]int64, error)
}

// Unbound names the endpoints of owner that a policy does not bind (REQ-010, #2307), sorted by name. For each endpoint
// it takes the issue record R of the directory's current user key K.
//
//   - K revoked at or after R.IssuedAt, or R marked revoked: the credential is dead (a delete or retire killed it), so
//     the endpoint is not counted.
//   - No record for K: unbound.
//   - Generation 0 and no store.IssuedTagResigned tag: unbound, issued before any policy.
//   - The tag and no revocation of K at all: unbound. The migration tags at step 2, but the old credential works until
//     step 4 revokes K.
//   - Generation above 0, or the tag with K revoked before R.IssuedAt (the finished migration): bound.
//
// Another owner's endpoint is not counted.
func Unbound(ctx context.Context, src EndpointSource, owner string) ([]string, error) {
	recs, _, err := src.List(ctx)
	if err != nil {
		return nil, err
	}
	issued, _, err := src.Issued(ctx)
	if err != nil {
		return nil, err
	}
	revs, err := src.Revocations(ctx)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]store.Issued, len(issued))
	for _, i := range issued {
		byKey[i.PublicKey] = i
	}
	var out []string
	for _, r := range recs {
		if r.Owner != owner {
			continue
		}
		if unboundEndpoint(byKey, revs, r.User) {
			a, err := r.Address()
			if err != nil {
				continue
			}
			out = append(out, a.String())
		}
	}
	slices.Sort(out)
	return out, nil
}

// unboundEndpoint applies the rule of Unbound to the user key k.
func unboundEndpoint(byKey map[string]store.Issued, revs map[string]int64, k string) bool {
	i, ok := byKey[k]
	if !ok {
		return true
	}
	rev, revoked := revs[k]
	if i.RevokedAt != "" {
		return false
	}
	at := int64(-1)
	if t, err := time.Parse(time.RFC3339, i.IssuedAt); err == nil {
		at = t.Unix()
		if revoked && rev >= at {
			return false
		}
	}
	switch {
	case i.Generation > 0:
		return false
	case slices.Contains(i.Tags, store.IssuedTagResigned):
		return !revoked
	}
	return true
}
