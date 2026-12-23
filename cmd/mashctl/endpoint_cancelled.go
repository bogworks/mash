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
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// The account JWT is replaced whole, so two administrators who change the account at the same moment can lose one
// another's revocation: a key that was cancelled is accepted again. These functions find the earlier keys of an
// address that this has happened to, so that delete and reissue can cancel them again.

// earlierKeys are the keys addr used before, each with the time its revocation has to reach: the newest issue time the
// issue record holds for it (the zero time when no time can be read). They are the recorded endpoint keys of the
// address that mash has revoked and, for a deleted address (marker is its retired marker), the marker's user key,
// recorded or not. A key in exclude (the current, new or staged key) is never an earlier one.
func earlierKeys(ctx context.Context, adm *admin.Admin, addr sap.Address, marker *store.Retired, exclude ...string) (map[string]time.Time, error) {
	recs, _, err := adm.Issued(ctx)
	if err != nil {
		return nil, err
	}
	keys := map[string]time.Time{}
	byKey := map[string]store.Issued{}
	for _, r := range recs {
		byKey[r.PublicKey] = r
		if r.Address == addr.Flat() && r.Kind == store.IssuedEndpoint && r.RevokedAt != "" {
			keys[r.PublicKey] = cancelBound(r)
		}
	}
	if marker != nil && marker.User != "" {
		bound := cancelBound(byKey[marker.User])
		if bound.IsZero() {
			bound = latestTime(marker.RetiredAt)
		}
		keys[marker.User] = bound
	}
	for _, k := range exclude {
		delete(keys, k)
	}
	return keys, nil
}

// cancelBound is the time a revocation of r's key has to reach: the newest issue time of the record, else the time it
// says the key was revoked.
func cancelBound(r store.Issued) time.Time {
	if t := latestTime(r.IssuedAt, r.MaxIssuedAt); !t.IsZero() {
		return t
	}
	return latestTime(r.RevokedAt)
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
// an error. All keys are answered by one read; with no keys nothing is read.
func stillAccepted(ctx context.Context, cfg config.Config, env func(string) string, servers int, keys map[string]time.Time) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	sorted := slices.Sorted(maps.Keys(keys))
	revs, err := keysRevokedAt(ctx, cfg, env, servers, sorted)
	if err != nil {
		return nil, err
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
