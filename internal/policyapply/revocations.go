package policyapply

import (
	"context"
	"fmt"
	"slices"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/store"
)

// IssuedKeys reads the issue record (admin.Admin.Issued): every user key mash issued, deleted endpoints' too.
type IssuedKeys interface {
	Issued(ctx context.Context) ([]store.Issued, bool, error)
}

// OwnKeys is the user keys whose revocations are mash's: those the issue record holds. The value is true when the
// record says the key was revoked. mash is one tenant of the NATS account, so a revocation of any other key is not
// its to require or to put back (#2658). A nil OwnKeys knows of no issue record: every revocation is then required.
type OwnKeys map[string]bool

// ReadOwnKeys reads the issue record. A nil record gives a nil OwnKeys. A record that does not exist is an error, as
// one that cannot be read is: it would name no key as mash's, so no revocation would be required. One that exists and
// is empty is valid.
func ReadOwnKeys(ctx context.Context, record IssuedKeys) (OwnKeys, error) {
	if record == nil {
		return nil, nil
	}
	recs, present, err := record.Issued(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the issue record: %w", err)
	}
	if !present {
		return nil, fmt.Errorf("read the issue record: bucket %s does not exist", store.IssuedBucket)
	}
	own := OwnKeys{}
	for _, r := range recs {
		own[r.PublicKey] = own[r.PublicKey] || r.RevokedAt != ""
	}
	return own, nil
}

// Lost is mash's revocations of want that have does not keep: gone, or dated earlier. Sorted.
func (o OwnKeys) Lost(have, want *jwt.AccountClaims) []string {
	var lost []string
	for k, at := range want.Revocations {
		if _, mine := o[k]; o != nil && !mine {
			continue
		}
		if got, has := have.Revocations[k]; !has || got < at {
			lost = append(lost, k)
		}
	}
	slices.Sort(lost)
	return lost
}

// Unrevoked is the keys the issue record says are revoked that have does not revoke at all. It covers a revocation made
// since the commit, which no committed record names: only its presence is checked, as the record's time can be later
// than the one in the account. Sorted.
func (o OwnKeys) Unrevoked(have *jwt.AccountClaims) []string {
	var out []string
	for k, revoked := range o {
		if _, has := have.Revocations[k]; revoked && !has {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}
