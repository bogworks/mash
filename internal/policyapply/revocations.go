package policyapply

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/store"
)

// IssuedKeys reads the issue record (admin.Admin.Issued): every user key mash issued, deleted endpoints' too.
type IssuedKeys interface {
	Issued(ctx context.Context) ([]store.Issued, bool, error)
}

// OwnKeys is the user keys whose revocations are mash's: those the issue record holds. The value is true when the
// record says the key was revoked. mash is one tenant of the NATS account, so a revocation of any other key is not
// its to require or to put back (#2658). Keys are held by the ID a revocation list names them by. A nil OwnKeys knows
// of no issue record: every revocation is then required.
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
		id := apply.RevocationKey(r.PublicKey)
		own[id] = own[id] || r.RevokedAt != ""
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

// OwedRevocations is what a reissue or a delete puts back into the account record: mash's revocations, so that a
// record another write lost them from is repaired by the write itself (#3029). Without that, each of two endpoints
// that lost one refused the other's repair. The zero value owes nothing. Keys are held by the ID a revocation list
// names them by, which for a post-quantum key is not the public key.
type OwedRevocations struct {
	// since is the date each key must be revoked at or after.
	since map[string]int64
	// present is the date to give a key that only has to be revoked, at any time: one the issue record calls revoked
	// and the record in force does not, whose time there can be later than the one in the account.
	present map[string]int64
	// inForce is the date the record in force gives each key the write itself revokes, when it gives one.
	inForce map[string]int64
}

// ReadOwedRevocations is what a write that revokes users at time at owes: the revocations of inForceJWT, the account
// record in force, of the keys the issue record names (all of them with a nil record), the keys that record calls
// revoked, and users. Another tenant's revocation is never among them.
func ReadOwedRevocations(ctx context.Context, inForceJWT string, record IssuedKeys, users []string, at time.Time) (OwedRevocations, error) {
	want, err := jwt.DecodeAccountClaims(inForceJWT)
	if err != nil {
		return OwedRevocations{}, fmt.Errorf("the account record in force does not decode: %w", err)
	}
	var recs []store.Issued
	if record != nil {
		var present bool
		if recs, present, err = record.Issued(ctx); err != nil {
			return OwedRevocations{}, fmt.Errorf("read the issue record: %w", err)
		}
		if !present {
			return OwedRevocations{}, fmt.Errorf("read the issue record: bucket %s does not exist", store.IssuedBucket)
		}
	}
	o := OwedRevocations{since: map[string]int64{}, present: map[string]int64{}, inForce: map[string]int64{}}
	own := map[string]bool{}
	for _, r := range recs {
		id := apply.RevocationKey(r.PublicKey)
		own[id] = true
		if _, in := want.Revocations[id]; in || r.RevokedAt == "" {
			continue
		}
		when, err := time.Parse(time.RFC3339, r.RevokedAt)
		if err != nil {
			when = at
		}
		o.present[id] = max(o.present[id], when.Unix())
	}
	for id, t := range want.Revocations {
		if record == nil || own[id] {
			o.since[id] = t
		}
	}
	for _, u := range users {
		id := apply.RevocationKey(u)
		o.since[id] = max(at.Unix(), want.Revocations[id])
		if t, in := want.Revocations[id]; in {
			o.inForce[id] = t
		}
		delete(o.present, id)
	}
	return o, nil
}

// Missing is what ac lacks of the revocations owed, each with the date to give it. No date it gives is lower than the
// one ac has.
func (o OwedRevocations) Missing(ac *jwt.AccountClaims) jwt.RevocationList {
	out := jwt.RevocationList{}
	for id, t := range o.since {
		if got, has := ac.Revocations[id]; !has || got < t {
			out[id] = t
		}
	}
	for id, t := range o.present {
		if _, has := ac.Revocations[id]; !has {
			out[id] = t
		}
	}
	return out
}

// MissingOnRerun is Missing for a run that may follow a finished one: user, a key the write revokes, need not be revoked
// as late as this run's time, only no earlier than the record in force has it.
func (o OwedRevocations) MissingOnRerun(ac *jwt.AccountClaims, user string) jwt.RevocationList {
	out, id := o.Missing(ac), apply.RevocationKey(user)
	if got, has := ac.Revocations[id]; has && got >= o.inForce[id] {
		delete(out, id)
	}
	return out
}

// AddTo adds to ac what it lacks.
func (o OwedRevocations) AddTo(ac *jwt.AccountClaims) {
	missing := o.Missing(ac)
	if len(missing) > 0 && ac.Revocations == nil {
		ac.Revocations = jwt.RevocationList{}
	}
	maps.Copy(ac.Revocations, missing)
}
