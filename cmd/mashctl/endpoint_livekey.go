package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// epUnsure says why epRevokedFor does not let a key with a revocation entry be signed: it cannot tell whether the key
// is still good, or it is good and one more issue record entry would leave its history not provably complete.
type epUnsure int

const (
	epSure         epUnsure = iota // it can tell
	epNoRecord                     // the key has no issue record: a plain reissue gives a new key
	epBadRecord                    // the record is damaged or incomplete: reissue and delete refuse the key too
	epNoRenewal                    // the record is full and holds no renewal's entry: a plain reissue gives a new key
	epNoRoom                       // the key is good, its record has no room for an entry: mashctl init raises the bucket
	epNoRoomRaised                 // the same in a bucket that already keeps the most entries: mashctl init leaves it
)

// epRevokedFor reports whether the user key pub is revoked for addr. The account JWT having no entry for the key
// answers it. An entry does not: renew and scripts/policymigrate keep an endpoint's key and revoke it at one second
// before the new credential, which cancels the old credential only. So a key with an entry is live when the directory
// names it for addr, its issue record is for addr and not marked revoked, and every revocation is dated before both the
// newest issue time recorded and the newest one a renewal recorded (admin.IssuedTimes.Renewed). No other entry shows
// that a revoked key is live: mashctl v0.6.5 and earlier recorded the time of the write, which can be later than the
// JWT's iat. unsure is not epSure (and revoked is false) for the directory's key whose record is missing, damaged or
// incomplete, or is full and may have dropped the renewal's entry. It is also not epSure for a live key whose history
// would not be provably complete with one more entry (admin.IssuedTimes.NextUnprovable): after that entry no command
// could revoke the key. err means the question could not be answered.
//
// cutoff is the latest revocation of a key that is live although it has one: a credential of the key is good only when
// it is issued later (enroll.IssuedLater). It is the zero time in every other case.
func epRevokedFor(ctx context.Context, adm *admin.Admin, cfg config.Config, env func(string) string, servers int, addr sap.Address, pub string) (revoked bool, cutoff time.Time, unsure epUnsure, err error) {
	if revoked, err = keyRevoked(ctx, cfg, env, servers, pub); err != nil || !revoked {
		return false, time.Time{}, epSure, err
	}
	failed := func(err error) (bool, time.Time, epUnsure, error) {
		return false, time.Time{}, epSure, errors.New(admin.RewordUnavailable(err.Error()))
	}
	answer := func(revoked bool, unsure epUnsure) (bool, time.Time, epUnsure, error) {
		return revoked, time.Time{}, unsure, nil
	}
	cur, _, err := adm.UserOf(ctx, addr)
	switch {
	case errors.Is(err, admin.ErrNoRecord):
		return answer(true, epSure)
	case err != nil:
		return failed(err)
	case cur != pub:
		return answer(true, epSure)
	}
	rec, found, err := adm.IssuedByKey(ctx, pub)
	switch {
	case err != nil:
		return failed(err)
	case !found:
		return answer(false, epNoRecord)
	case rec.Address != addr.Flat() || rec.RevokedAt != "":
		return answer(true, epSure)
	}
	times, found, err := adm.IssuedHistoryByKey(ctx, pub)
	var bad *admin.MalformedIssuedAtError
	var incomplete *admin.IncompleteHistoryError
	switch {
	case errors.As(err, &bad), errors.As(err, &incomplete):
		return answer(false, epBadRecord)
	case err != nil:
		return failed(err)
	case !found:
		return answer(false, epNoRecord)
	case times.Truncated && !times.Covered:
		return answer(false, epBadRecord)
	}
	rev, err := keyRevokedAt(ctx, cfg, env, servers, pub, revReadFull)
	if err != nil {
		return failed(err)
	}
	switch {
	case rev.Latest.Unix() >= times.Max.Unix():
		return answer(true, epSure)
	case !times.Renewed.IsZero() && times.Renewed.Unix() > rev.Latest.Unix():
		switch {
		case !times.NextUnprovable:
			return false, rev.Latest, epSure, nil
		case times.Limit < store.IssuedHistory:
			return answer(false, epNoRoom)
		}
		return answer(false, epNoRoomRaised)
	case times.Truncated && times.Renewed.IsZero():
		return answer(false, epNoRenewal)
	}
	return answer(true, epSure)
}

// epUnsureDetail is the refusal for a key that epRevokedFor is unsure of; what names the key.
func epUnsureDetail(what string, unsure epUnsure) string {
	if unsure.noRoom() {
		return fmt.Sprintf("the issue record of %s has no room for another entry: its bucket has no history marker, so with one more entry mashctl could not show that the history is complete, and endpoint reissue and endpoint delete would then refuse the key; nothing was changed", what)
	}
	why, after := "the key has no issue record", ""
	switch unsure {
	case epBadRecord:
		why, after = "its issue record is damaged or incomplete", "endpoint reissue and endpoint delete refuse this key too, so revoke it by hand in the account JWT; "
	case epNoRenewal:
		why = "its issue record is full and no longer holds an entry of a renewal"
	}
	return fmt.Sprintf("the account has a revocation for %s, and %s, so mashctl cannot tell whether the key is still good; %snothing was changed", what, why, after)
}

// noRoom reports whether the key is good and only its issue record has no room.
func (u epUnsure) noRoom() bool { return u == epNoRoom || u == epNoRoomRaised }

// epInitHint is the hint for epNoRoom.
const epInitHint = "mashctl init --config <file>"

// epStagedUnsure is the detail and the hint for a staged key that epRevokedFor is unsure of. There is no hint with a
// damaged or incomplete record, nor for epNoRoomRaised; the staged file of a key with no room is kept. A plain reissue
// reads the pending file beside the endpoint's creds path and would refuse it again, so that file is removed first; a
// pending file beside a join file is not read by it.
func epStagedUnsure(cfg config.Config, addr sap.Address, pending string, unsure epUnsure) (detail, hint string) {
	detail = epUnsureDetail("the staged key "+pending, unsure)
	switch unsure {
	case epBadRecord, epNoRoomRaised:
		return detail, ""
	case epNoRoom:
		return detail, epInitHint
	}
	hint = "mashctl endpoint reissue " + addr.String()
	if cp, err := credsFileFor(cfg, addr); err == nil && pending == cp+".pending" {
		detail += fmt.Sprintf("; remove that file, then get a new key with %s", hint)
		hint = "rm " + pending
	}
	return detail, hint
}
