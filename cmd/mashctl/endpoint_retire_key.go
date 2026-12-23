package main

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/keysource"
	"github.com/bogworks/mash/internal/sap"
)

// removalKeys is the user keys of an endpoint whose directory record is damaged, or that has none and only an unsigned
// entry in the retired names (damaged is false then), for its removal, the newest first: from the signed issue record, its creds file, its connected session, or marked, the key in the signed marker of a removal
// that began. Never from the record. Nothing is changed. When the sources name more than one, the administrator gave each
// of them to this endpoint and none may stay. A key that is cancelled already is given too when no source names another,
// so that a removal that stopped after the revocation can be finished; but not when something may hide a newer key.
func removalKeys(ctx context.Context, cfg config.Config, env func(string) string, adm *admin.Admin, servers int, addr sap.Address, marked string, damaged bool) ([]string, error) {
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
		return nil, failErr(err)
	}
	kp, account, err := ks.Account()
	if err != nil {
		return nil, failErr(err)
	}
	kp.Wipe()
	src := keysource.Sources{Account: account, Dir: cfg.Dir, Now: time.Now()}
	if src.Held, err = keysource.HeldKeys(ks, account); err != nil {
		return nil, failErr(err)
	}
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return nil, failErr(err)
	}
	defer nc.Close()
	params := apply.RevokeParams{Keys: ks, Resolver: apply.NATS{Conn: nc, Inventory: servers}, Servers: servers}
	if src.Canceled, err = apply.Revocations(ctx, params); err != nil {
		return nil, failed("the account cannot be read", err)
	}

	// Each of these may fail while another names the key.
	var notes []string
	scan, err := scanConns(ctx, nc, account, servers)
	src.Live = keysource.Sessions(scan.Conns)
	whole := err == nil && scan.Incomplete == ""
	if !whole {
		notes = append(notes, "not every connected session could be seen")
	}
	// An endpoint can add keys to the issue record. Its share of the time leaves enough for the removal.
	sctx, cancel := context.WithTimeout(ctx, adminShare(ctx))
	defer cancel()
	var unsigned []string
	if src.Issued, unsigned, _, err = adm.IssuedUnsignedKeys(sctx); err != nil {
		whole = false
		notes = append(notes, "the issue record could not be read")
	}
	found, err := src.IssueRecord(addr)
	if err != nil {
		return nil, failed("its key is not known", err)
	}
	creds, cnotes := src.Credentials(addr)
	found, notes = append(found, creds...), append(notes, cnotes...)
	if marked != "" {
		found = append(found, keysource.Source{Key: marked, From: "the retired names", Err: src.Cancelled(marked, 0)})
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
		return use, nil
	}
	if marked != "" { // the removal that wrote it saw the record while it was good
		return []string{marked}, nil
	}
	// Every key that is known is cancelled. A key in the issue record without a signed entry can be a newer one of this
	// endpoint whose entries were pushed out.
	hidden := slices.ContainsFunc(unsigned, func(k string) bool { return nkeys.IsValidPublicUserKey(k) && src.Cancelled(k, 0) == nil })
	if old != nil && whole && !hidden {
		return []string{old.Key}, nil
	}
	if old != nil && hidden {
		notes = append(notes, "the keys known of it are cancelled, but it may have a newer one: the issue record holds keys that nothing signed names")
	}
	e := refuse("no trusted source names its key")
	if len(notes) > 0 {
		e.Msg += " (" + strings.Join(notes, "; ") + ")"
	}
	return nil, e.WithHint("give its public key to the script signrecords (docs/operations.md, Signed records), then delete it")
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
