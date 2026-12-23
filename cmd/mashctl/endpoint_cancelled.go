package main

import (
	"context"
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

// earlierKeys are the keys addr used before, each with the time its revocation has to reach (cancelBound). They are
// the recorded endpoint keys of the address that mash has revoked and, for a deleted address (marker is its retired
// marker), the marker's user key, recorded or not, unless the issue record says it belongs to another address now. A
// key in exclude (the current, new or staged key) is never an earlier one. damaged says which entries of the issue
// record could not be used: their keys are not looked at.
func earlierKeys(ctx context.Context, adm *admin.Admin, addr sap.Address, marker *store.Retired, exclude ...string) (keys map[string]time.Time, damaged []error, err error) {
	recs, _, damaged, err := adm.IssuedReadable(ctx)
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
	for _, k := range exclude {
		delete(keys, k)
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
	if err != nil || !found || (t.Truncated && !t.Covered) {
		return latestTime(r.IssuedAt, r.RevokedAt)
	}
	return t.Max
}

// warnDamaged says that damaged entries of the issue record may hide an earlier key of addr.
func warnDamaged(stderr io.Writer, addr sap.Address, damaged []error) {
	if len(damaged) > 0 {
		fmt.Fprintf(stderr, "warning: not every earlier key of %s could be checked: %s\n", addr, config.Clean(plainMsg(damaged[0].Error())))
	}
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
// an error. read holds the answers of a read already made, or is nil. The keys it does not cover are answered by one
// read; with no such key nothing is read.
func stillAccepted(ctx context.Context, cfg config.Config, env func(string) string, servers int, keys map[string]time.Time, read map[string]apply.KeyRevocationTimes) ([]string, error) {
	sorted := slices.Sorted(maps.Keys(keys))
	revs := map[string]apply.KeyRevocationTimes{}
	var missing []string
	for _, k := range sorted {
		if rev, ok := read[k]; ok {
			revs[k] = rev
		} else {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		more, err := keysRevokedAt(ctx, cfg, env, servers, missing)
		if err != nil {
			return nil, err
		}
		maps.Copy(revs, more)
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

// revokeChecked cancels users in one call, all at one time, after checking for each of them that a revocation at that
// time covers it (the issue record, and the creds file at credsPath when there is one). One refusal refuses all, and
// then checkErr is set and nothing was revoked. revokeErr is the revocation's own failure.
func revokeChecked(ctx context.Context, adm *admin.Admin, cfg config.Config, env func(string) string, servers int, name, credsPath string, users []string, out *proofBuffer, stderr io.Writer) (checkErr, revokeErr error) {
	at := retireRevokeNow() // one reading: the checks and the revocation use the same time
	// The issue record is read first: a key whose recorded history is future-dated, or cannot be shown to be
	// complete, refuses the removal.
	targets := make([]ctl.RevokeTarget, len(users))
	for i, u := range users {
		targets[i] = ctl.RevokeTarget{Name: name, Key: u}
	}
	if err := ctl.CheckNotFutureIssued(ctx, adm, targets, at, stderr); err != nil {
		return err, nil
	}
	// The creds file is an optional source of a user's JWT. A JWT dated after the revocation time, or a creds file
	// that exists but cannot be checked, refuses.
	if credsPath != "" {
		for _, u := range users {
			claims, err := credsIssuedClaims(credsPath, u)
			if err == nil {
				err = refuseFutureIssued(name, claims, at)
			} else {
				err = fmt.Errorf("%w; nothing was changed", err)
			}
			if err != nil {
				return err, nil
			}
		}
	}
	if _, err := revokeUsers(ctx, cfg, env, servers, users, out, func() time.Time { return at }); err != nil {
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
