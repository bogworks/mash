package main

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/keysource"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// moreKeys is why an endpoint may have a key that removalKeys did not find, and what to do about it ("" to run the command
// again). The keys that are known are cancelled then and nothing is removed: a removal retires the name, and after that
// no command cancels a key that was missed. With retired the name is in the signed retired names already, where the script
// signrecords refuses it: the removal is finished then, and says so. It is not set while it could not be checked whose the
// unknown keys are, because a later run can still find that out.
type moreKeys struct {
	why, hint string
	retired   bool
}

// issueShare is the time that a removal gives the reading of the issue record; a test replaces it.
var issueShare = adminShare

const hintLonger = "run it again with a longer admin_timeout, such as MASH_ADMIN_TIMEOUT=30m"

// errMoreKeys ends a removal after the known keys were cancelled.
var errMoreKeys = errors.New("the endpoint may have other keys")

// removalKeys is the user keys of an endpoint whose directory record is damaged, or that has none and only an unsigned
// entry in the retired names (damaged is false then), for its removal, the newest first: from the signed issue record, its creds file, its connected session, marked, the key in the
// signed marker of a removal that began, or known, the key in the record before it was damaged. Never
// from the damaged record. Nothing is changed. When the sources name more than one, the administrator gave each
// of them to this endpoint and none may stay. A known key is given whatever the account says of it: a revocation covers what
// was issued before it, not a credential that the key got since. Another key that is cancelled already is given when no source names another,
// so that a removal that stopped after the revocation can be finished; but not when something may hide a newer key. more is
// set when there may be others.
func removalKeys(ctx context.Context, cfg config.Config, env func(string) string, adm *admin.Admin, servers int, addr sap.Address, damaged bool, marked string, known ...string) (keys []string, more *moreKeys, err error) {
	refuse := func(why string) *cliframe.Error {
		if !damaged {
			return cliframe.Failf("%s has no directory record and %s; no key was cancelled and nothing was changed", addr, plainMsg(why)).WithWrapAt(68)
		}
		return cliframe.Failf("the directory record of %s is damaged and %s; nothing was changed", addr, plainMsg(why)).WithWrapAt(68)
	}
	failed := func(what string, err error) *cliframe.Error {
		return refuse(what + ": " + admin.RewordUnavailable(err.Error()))
	}
	ks, err := openKeys(cfg, env)
	if err != nil {
		return nil, nil, failErr(err)
	}
	kp, account, err := ks.Account()
	if err != nil {
		return nil, nil, failErr(err)
	}
	kp.Wipe()
	src := keysource.Sources{Account: account, Dir: cfg.Dir, Now: time.Now()}
	if src.Held, err = keysource.HeldKeys(ks, account); err != nil {
		return nil, nil, failErr(err)
	}
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return nil, nil, failErr(err)
	}
	defer nc.Close()
	params := apply.RevokeParams{Keys: ks, Resolver: apply.NATS{Conn: nc, Inventory: servers}, Servers: servers}
	// A key that one server still accepts is not cancelled.
	if src.Canceled, err = apply.RevocationsInEveryCopy(ctx, params); err != nil {
		return nil, nil, failed("the account cannot be read", err)
	}

	// Each of these may fail while another names the key.
	var notes []string
	scan, err := scanConns(ctx, nc, account, servers)
	src.Live = keysource.Sessions(scan.Conns)
	whole := err == nil && scan.Incomplete == ""
	if !whole {
		notes = append(notes, "not every connected session could be seen")
	}
	// This reads the whole issue record, to which an endpoint can add keys. Its share of the time leaves enough for the
	// removal; a record that does not fit in it needs a longer admin_timeout.
	sctx, cancel := context.WithTimeout(ctx, issueShare(ctx))
	defer cancel()
	late := func() bool { return errors.Is(sctx.Err(), context.DeadlineExceeded) }
	var unsigned []admin.UnsignedKey
	if src.Issued, unsigned, _, err = adm.IssuedUnsignedKeys(sctx); err != nil {
		whole = false
		more = &moreKeys{why: "the issue record could not be read: " + admin.RewordUnavailable(err.Error())}
		if late() {
			more = &moreKeys{why: "the issue record could not be read in time", hint: hintLonger}
		}
		notes = append(notes, more.why)
	}
	found, err := src.IssueRecord(addr)
	if err != nil {
		return nil, nil, failed("its key is not known", err)
	}
	creds, cnotes := src.Credentials(addr)
	found, notes = append(found, creds...), append(notes, cnotes...)
	retiring := marked != ""
	if retiring {
		known = append(known, marked)
	}
	for _, k := range known {
		found = append(found, keysource.Source{Key: k, From: "an entry with the administrator's signature"})
	}

	slices.SortStableFunc(found, func(a, b keysource.Source) int { return cmp.Compare(b.At, a.At) })
	var use []string
	var old *keysource.Source
	for i, f := range found {
		switch {
		case f.Err != nil:
			if old == nil {
				old = &found[i]
			}
		case !slices.Contains(use, f.Key):
			use = append(use, f.Key)
		}
	}
	if len(use) > 0 {
		if more == nil {
			hidden, unchecked := hiddenKeys(sctx, adm, src, unsigned, addr, use...)
			if len(hidden) > 0 {
				note, hint := hiddenNote(src, hidden, unchecked)
				if late() {
					hint = hintLonger
				}
				more = &moreKeys{why: note, hint: hint, retired: retiring && unchecked == ""}
			}
		}
		return use, more, nil
	}
	hint := "give its public key to the script signrecords (docs/operations.md, Signed records), then delete it"
	if old != nil {
		// Every key that is known is cancelled. A key whose signed entries may have been pushed out of the issue record can
		// be a newer one of this endpoint.
		hidden, unchecked := hiddenKeys(sctx, adm, src, unsigned, addr, old.Key)
		switch {
		case len(hidden) == 0 && whole:
			return []string{old.Key}, nil, nil
		case len(hidden) > 0:
			var note string
			note, hint = hiddenNote(src, hidden, unchecked)
			notes = append(notes, "the keys known of it are cancelled, but it may have a newer one: "+note)
		}
	}
	if late() {
		hint = hintLonger
	}
	e := refuse("no trusted source names its key")
	if len(notes) > 0 {
		e.Msg += " (" + strings.Join(notes, "; ") + ")"
	}
	return nil, nil, e.WithHint(hint)
}

// hiddenNote says that hiddenKeys found keys, and what to do.
func hiddenNote(src keysource.Sources, hidden []string, unchecked string) (note, hint string) {
	if unchecked != "" { // one of them may be another endpoint's: nobody is told to cancel it
		return "whose the unknown keys are could not be checked: " + unchecked, "run it again; if a record is unreadable, repair that one first (docs/operations.md, Signed records)"
	}
	note = "unsigned entries fill the issue record of " + count(len(hidden), "key")
	if slices.ContainsFunc(hidden, func(k string) bool { return src.Cancelled(k, 0) != nil }) {
		note += ", of which a cancelled one may have been renewed"
	}
	return note, "see docs/operations.md, A key that the issue record hides, for " + names(hidden)
}

// hiddenKeys is the keys of unsigned that may be a key of addr which the issue record no longer shows: unsigned entries
// fill its history, it is not cancelled for every issue time and not among known, and no signed directory record gives it to
// another endpoint. Any other revocation says nothing of a credential that the key got since. unchecked says why one of them
// may be another endpoint's all the same.
func hiddenKeys(ctx context.Context, adm *admin.Admin, src keysource.Sources, unsigned []admin.UnsignedKey, addr sap.Address, known ...string) (hidden []string, unchecked string) {
	for _, k := range unsigned {
		if k.Full && nkeys.IsValidPublicUserKey(k.Key) && src.Cancelled(k.Key, ctl.RevokedForAll.Unix()) == nil && !slices.Contains(known, k.Key) {
			hidden = append(hidden, k.Key)
		}
	}
	if len(hidden) == 0 {
		return nil, ""
	}
	recs, bad, err := adm.List(ctx)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return hidden, "the directory could not be read in time"
		}
		return hidden, "the directory cannot be read"
	}
	hidden = slices.DeleteFunc(hidden, func(k string) bool {
		return slices.ContainsFunc(recs, func(r store.Record) bool {
			return r.User == k && (sap.Address{Owner: r.Owner, Group: r.Group, Instance: r.Instance}) != addr
		})
	})
	var others []string
	for _, b := range bad {
		if a, err := sap.AddressFromFlat(b.Key); err == nil && a != addr {
			others = append(others, a.String())
		}
	}
	if len(others) > 0 {
		return hidden, "unreadable: " + names(others)
	}
	return hidden, ""
}

// alreadyCancelled reports whether the account cancels every credential of key issued up to until.
func alreadyCancelled(ctx context.Context, cfg config.Config, env func(string) string, servers int, key string, until time.Time) bool {
	canceled, err := accountRevocations(ctx, cfg, env, servers)
	return err == nil && (&keysource.Sources{Canceled: canceled}).Cancelled(key, until.Unix()) != nil
}

// accountRevocations is every revocation in the account's JWT, on any server.
func accountRevocations(ctx context.Context, cfg config.Config, env func(string) string, servers int) (map[string]time.Time, error) {
	ks, err := openKeys(cfg, env)
	if err != nil {
		return nil, err
	}
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return nil, err
	}
	defer nc.Close()
	return apply.Revocations(ctx, apply.RevokeParams{Keys: ks, Resolver: apply.NATS{Conn: nc, Inventory: servers}, Servers: servers})
}

// adminShare is a third of the time ctx has left.
func adminShare(ctx context.Context) time.Duration {
	if end, ok := ctx.Deadline(); ok {
		return time.Until(end) / 3
	}
	return config.DefaultAdminTimeout / 3
}
