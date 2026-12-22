package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
)

// epUnsure says why epRevokedFor cannot tell whether a key with a revocation entry is still good.
type epUnsure int

const (
	epSure      epUnsure = iota // it can tell
	epNoRecord                  // the key has no issue record: a plain reissue gives a new key
	epBadRecord                 // the record is damaged or incomplete: reissue and delete refuse the key too
)

// epRevokedFor reports whether the user key pub is revoked for addr. The account JWT having no entry for the key
// answers it. An entry does not: renew keeps an endpoint's key and revokes it at one second before the new credential,
// which cancels the old credential only. So a key with an entry is live when the directory names it for addr, its issue
// record is for addr and not marked revoked, and every revocation is dated before the newest issue time recorded.
// unsure is not epSure (and revoked is false) for the directory's key whose record is missing, damaged or incomplete:
// there is no issue time to compare with. err means the question could not be answered.
func epRevokedFor(ctx context.Context, adm *admin.Admin, cfg config.Config, env func(string) string, servers int, addr sap.Address, pub string) (revoked bool, unsure epUnsure, err error) {
	if revoked, err = keyRevoked(ctx, cfg, env, servers, pub); err != nil || !revoked {
		return false, epSure, err
	}
	failed := func(err error) (bool, epUnsure, error) {
		return false, epSure, errors.New(admin.RewordUnavailable(err.Error()))
	}
	cur, _, err := adm.UserOf(ctx, addr)
	switch {
	case errors.Is(err, admin.ErrNoRecord):
		return true, epSure, nil
	case err != nil:
		return failed(err)
	case cur != pub:
		return true, epSure, nil
	}
	rec, found, err := adm.IssuedByKey(ctx, pub)
	switch {
	case err != nil:
		return failed(err)
	case !found:
		return false, epNoRecord, nil
	case rec.Address != addr.Flat() || rec.RevokedAt != "":
		return true, epSure, nil
	}
	times, found, err := adm.IssuedHistoryByKey(ctx, pub)
	var bad *admin.MalformedIssuedAtError
	var incomplete *admin.IncompleteHistoryError
	switch {
	case errors.As(err, &bad), errors.As(err, &incomplete):
		return false, epBadRecord, nil
	case err != nil:
		return failed(err)
	case !found:
		return false, epNoRecord, nil
	case times.Truncated && !times.Covered:
		return false, epBadRecord, nil
	}
	rev, err := keyRevokedAt(ctx, cfg, env, servers, pub, revReadFull)
	if err != nil {
		return failed(err)
	}
	return rev.Latest.Unix() >= times.Max.Unix(), epSure, nil
}

// epUnsureDetail is the refusal for a key that epRevokedFor is unsure of; what names the key.
func epUnsureDetail(what string, unsure epUnsure) string {
	why, after := "the key has no issue record", ""
	if unsure == epBadRecord {
		why, after = "its issue record is damaged or incomplete", "endpoint reissue and endpoint delete refuse this key too, so revoke it by hand in the account JWT; "
	}
	return fmt.Sprintf("the account has a revocation for %s, and %s, so mashctl cannot tell whether the key is still good; %snothing was changed", what, why, after)
}

// epStagedUnsure is the detail and the hint for a staged key that epRevokedFor is unsure of. There is a hint only with no
// issue record. A plain reissue reads the pending file beside the endpoint's creds path and would refuse it again, so
// that file is removed first; a pending file beside a join file is not read by it.
func epStagedUnsure(cfg config.Config, addr sap.Address, pending string, unsure epUnsure) (detail, hint string) {
	detail = epUnsureDetail("the staged key "+pending, unsure)
	if unsure != epNoRecord {
		return detail, ""
	}
	hint = "mashctl endpoint reissue " + addr.String()
	if cp, err := credsFileFor(cfg, addr); err == nil && pending == cp+".pending" {
		detail += fmt.Sprintf("; remove that file, then get a new key with %s", hint)
		hint = "rm " + pending
	}
	return detail, hint
}
