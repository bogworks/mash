package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// The account JWT is replaced whole, so two administrators who change the account at the same moment can lose one
// another's revocation: a key that was cancelled is accepted again. These functions find the earlier keys of an
// address that this has happened to, so that delete and reissue can cancel them again.

// errNotListed: the issue record holds more keys than could be read in the time there is for them.
var errNotListed = errors.New("the issue record could not be read in time")

// issueShare is the time a removal has for the whole issue record; a test replaces it.
var issueShare = adminShare

// earlierKeys are the keys addr used before, each with the time its revocation has to reach (cancelBound). They are
// the recorded endpoint keys of the address that mash has revoked and, for a deleted address (marker is its retired
// marker), the marker's user key, recorded or not, unless the issue record says it belongs to another address now.
// damaged says which entries of the issue record could not be used: their keys are not looked at. An endpoint can add
// keys to the issue record, so the list has a share of the time only; when that is not enough, damaged says so
// (errNotListed), and keys has the marker's key at most.
func earlierKeys(ctx context.Context, adm *admin.Admin, addr sap.Address, marker *store.Retired) (keys map[string]time.Time, damaged []error, err error) {
	lctx, cancel := context.WithTimeout(ctx, issueShare(ctx))
	defer cancel()
	recs, _, damaged, err := adm.IssuedReadable(lctx)
	if err != nil && lctx.Err() != nil && ctx.Err() == nil {
		recs, damaged, err = nil, []error{errNotListed}, nil
		if marker != nil && marker.User != "" {
			var rec store.Issued
			var found bool
			if rec, found, err = adm.IssuedByKey(ctx, marker.User); found {
				recs = append(recs, rec)
			}
		}
	}
	if err != nil {
		return nil, nil, err
	}
	keys = map[string]time.Time{}
	byKey := map[string]store.Issued{}
	for _, r := range recs {
		byKey[r.PublicKey] = r
		if r.Address == addr.Flat() && r.Kind == store.IssuedEndpoint && r.RevokedAt != "" {
			keys[r.PublicKey] = cancelBound(ctx, adm, r)
		}
	}
	if marker != nil && marker.User != "" {
		rec, recorded := byKey[marker.User]
		if !recorded || rec.Address == addr.Flat() {
			bound, known := keys[marker.User]
			if recorded && !known {
				bound = cancelBound(ctx, adm, rec)
			}
			if bound.IsZero() {
				bound = latestTime(marker.RetiredAt)
			}
			keys[marker.User] = bound
		}
	}
	return keys, damaged, nil
}

// cancelBound is the time a revocation of r's key has to reach: the newest issue time the issue record holds for it
// (the zero time when no time can be read). An entry without max_issued_at does not say what older revisions hold, so
// they are read. When they cannot all be read, the time the key was revoked counts too: the revocation was made then,
// after every issue time was checked.
func cancelBound(ctx context.Context, adm *admin.Admin, r store.Issued) time.Time {
	if !latestTime(r.MaxIssuedAt).IsZero() {
		return latestTime(r.IssuedAt, r.MaxIssuedAt)
	}
	t, found, err := adm.IssuedHistoryByKey(ctx, r.PublicKey)
	if err != nil || !found || (t.Truncated || t.PushedOut) && !t.Covered {
		return latestTime(r.IssuedAt, r.RevokedAt)
	}
	return t.Max
}

// warnDamaged says that damaged entries of the issue record may hide an earlier key of addr.
func warnDamaged(stderr io.Writer, addr sap.Address, damaged []error) {
	switch {
	case slices.Contains(damaged, errNotListed):
		fmt.Fprintf(stderr, "warning: %s\n", notAllChecked(addr))
	case len(damaged) > 0:
		fmt.Fprintf(stderr, "warning: not every earlier key of %s could be checked: %s\n", addr, config.Clean(plainMsg(damaged[0].Error())))
	}
}

// notAllChecked says what errNotListed means for addr.
func notAllChecked(addr sap.Address) string {
	return fmt.Sprintf("not every earlier key of %s could be checked in time; an old credential may still work", addr)
}

// latestTime is the latest of the RFC 3339 times that can be read, or the zero time.
func latestTime(values ...string) time.Time {
	var out time.Time
	for _, v := range values {
		if t, err := time.Parse(time.RFC3339, v); err == nil && t.After(out) {
			out = t
		}
	}
	return out
}

// stillAccepted are the keys, sorted, that some server still accepts: not every server's account JWT revokes them as
// of their time or later (an older revocation, as a renewal leaves, does not count). A server that does not answer is
// an error. read holds the answers of a read already made, which must cover every key; with a nil read the keys are
// read here, all at once, and with no keys nothing is read.
func stillAccepted(ctx context.Context, cfg config.Config, env func(string) string, servers int, keys map[string]time.Time, read map[string]apply.KeyRevocationTimes) ([]string, error) {
	sorted := slices.Sorted(maps.Keys(keys))
	revs := read
	if revs == nil && len(sorted) > 0 {
		var err error
		if revs, err = keysRevokedAt(ctx, cfg, env, servers, sorted); err != nil {
			return nil, err
		}
	}
	var out []string
	for _, k := range sorted {
		rev := revs[k]
		if bound := keys[k]; bound.IsZero() || !rev.All || rev.Earliest.Unix() < bound.Unix() {
			out = append(out, k)
		}
	}
	return out, nil
}

// revocationCovers checks for each of users that a revocation covers it: the issue record, and the creds file at credsPath
// when there is one. It gives the time to revoke each at, which is at unless ctl.CheckNotFutureIssued says a later one. It
// changes nothing.
func revocationCovers(ctx context.Context, adm *admin.Admin, cfg config.Config, env func(string) string, servers int, name, credsPath string, users []string, at time.Time, stderr io.Writer) (map[string]time.Time, error) {
	times := make(map[string]time.Time, len(users))
	// The issue record is read first: a key whose recorded history is future-dated, or cannot be shown to be
	// complete, refuses the removal.
	for _, u := range users {
		until, err := ctl.CheckNotFutureIssued(ctx, adm, []ctl.RevokeTarget{{Name: name, Key: u}}, at, stderr)
		var cut *ctl.HistoryCutError
		if errors.As(err, &cut) && alreadyCancelled(ctx, cfg, env, servers, u, cut.Max) {
			until, err = map[string]time.Time{u: at}, nil // by an earlier run, whose own entry filled the history
		}
		if err != nil {
			return nil, err
		}
		times[u] = until[u]
	}
	// The creds file is an optional source of a user's JWT. A JWT dated after the revocation time, or a creds file
	// that exists but cannot be checked, refuses.
	if credsPath != "" {
		for _, u := range users {
			claims, err := credsIssuedClaims(credsPath, u)
			if err != nil {
				return nil, fmt.Errorf("%w; nothing was changed", err)
			}
			if err := refuseFutureIssued(name, claims, times[u]); err != nil {
				return nil, err
			}
		}
	}
	return times, nil
}

// latestFor is the latest of the times that at gives for users. One account write under a policy revokes all its keys at
// one time, and each of them is given up for good.
func latestFor(users []string, at func(user string) time.Time) time.Time {
	var out time.Time
	for _, u := range users {
		if t := at(u); t.After(out) {
			out = t
		}
	}
	return out
}

// revokeChecked cancels users in one call after revocationCovers has passed them. One refusal refuses
// all, and then checkErr is set and nothing was revoked. revokeErr is the revocation's own failure, or that of the last
// check of the name lock l, right before the push. push, when not nil, revokes in place of revokeUsers, each key at the
// time that at gives for it.
func revokeChecked(ctx context.Context, l admin.NameLock, adm *admin.Admin, cfg config.Config, env func(string) string, servers int, name, credsPath string, users []string, out *proofBuffer, stderr io.Writer,
	push func(ctx context.Context, at func(user string) time.Time) error) (checkErr, revokeErr error) {
	at := retireRevokeNow() // one reading: the checks and the revocation use the same time
	times, err := revocationCovers(ctx, adm, cfg, env, servers, name, credsPath, users, at, stderr)
	if err != nil {
		return err, nil
	}
	if push == nil {
		push = func(ctx context.Context, at func(string) time.Time) error {
			_, err := revokeUsers(ctx, cfg, env, servers, users, out, at, l.Check)
			return err
		}
	}
	if err := push(ctx, func(u string) time.Time { return times[u] }); err != nil {
		return nil, err
	}
	for _, u := range users {
		ctl.MarkRevoked(ctx, adm, u, at, stderr)
	}
	return nil, nil
}

// printWarnings keeps the warnings of a revocation; the rest of its lines are the acknowledgement counts.
func printWarnings(out string, stderr io.Writer) {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "warning: ") {
			fmt.Fprintln(stderr, l)
		}
	}
}
