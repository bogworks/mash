package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// credsFileFor is where the endpoint's creds live: an existing owner.group.instance.creds in the config directories.
func credsFileFor(cfg config.Config, addr sap.Address) (string, error) {
	p := cfg.Find(addr.String() + ".creds")
	if p == "" {
		return "", config.ErrNoConfigDir
	}
	return p, nil
}

// afterRetireRead is a test seam called between the directory read and the guarded delete.
var afterRetireRead func()

// beforeRetireRevoke is a test seam called inside the guarded removal, under the name's lock, before the creds check
// and the revoke.
var beforeRetireRevoke func()

// deprovisionIfUser is the guarded server removal; a test replaces it to fail after the record is gone.
var deprovisionIfUser = (*admin.Admin).DeprovisionIfUser

// retireEarlierKeys lists the earlier keys for a removal (earlierKeys); a test replaces it.
var retireEarlierKeys = earlierKeys

// retireRevokeNow is the clock for the revocation time the future-dated creds check compares against; a test replaces it.
var retireRevokeNow = time.Now

// retirePush pushes the account record that drops the endpoint's user key at the revocation time at: the engine's
// operator-signed write under a policy (REQ-010). users is the current key, first, and the others to cancel with it.
type retirePush func(ctx context.Context, users []string, at time.Time, check func(context.Context) error) error

// policyRemoval runs deprovision, the guarded removal of addr, around the account write of a delete under a policy, on
// the engine that holds the policy lock (policyHoldDelete). It returns as policyDeleteRun does.
type policyRemoval func(ctx context.Context, addr sap.Address, again string, deprovision func(retirePush) error) (*policyDeleted, error, error)

// policyAccount is how a delete writes the account of the policy in force, on the engine that holds the policy lock.
type policyAccount struct {
	remove policyRemoval
	// cancel revokes keys of the deleted endpoint addr in one proved write, and says how many lost revocations of
	// other keys that write put back.
	cancel func(ctx context.Context, addr sap.Address, users []string, at time.Time, check func(context.Context) error) (revokeProof, int, error)
}

// policyDeleted is what the account write of a delete under a policy did.
type policyDeleted struct {
	servers int
	wrote   bool // false when the removal ran but pushed nothing (the key was already gone)
	proof   revokeProof
	putBack int // the lost revocations of other keys the write put back
}

// retireOpts are the choices of one removal.
type retireOpts struct {
	list        string // the `endpoint list` command, with the global flags the person gave
	dryRun, yes bool
	detail      bool                        // --detail: the target warnings always print
	again       string                      // the command that finishes a partial removal
	create      string                      // the create of the same address, which finishes one that was cut off
	confirm     func(messages uint64) error // asks the person; called when neither --yes nor --dry-run was given
}

// retireResult is what one removal did.
type retireResult struct {
	planned   bool        // --dry-run: nothing was changed
	messages  uint64      // the messages the inbox held when the removal began
	hadInbox  bool        // whether the inbox stream existed when the removal began
	renamedTo string      // where the creds file was put aside, when it was
	keys      int         // the keys it cancelled
	proof     revokeProof // the servers the key revocation was proved on

	cancelledAgain int  // the lost keys: a server still accepted them, and they were cancelled again
	hadRecord      bool // the endpoint had a directory record: the lost keys are earlier keys of it
	cancelOnly     bool // cancelling those keys was all there was to do
	putBack        int  // the lost revocations of other keys that the write under a policy put back

	again string // set when not every earlier key could be checked in time: the command that does it

	policy *policyDeleted // set when the account write ran under a policy
}

// plainMsg drops the program prefix the libraries put on a message.
func plainMsg(m string) string {
	return strings.TrimPrefix(strings.TrimPrefix(m, "mash: "), "mashctl: ")
}

// retireAddress removes the endpoint at addr as opts says. Its failures are *cliframe.Error values: exit 2 for a missing terminal, exit 1 for the rest. A removal that did part of its work says so, and running the
// same command again finishes it.
func retireAddress(addr sap.Address, opts retireOpts, env func(string) string, lookup config.Lookup, stderr io.Writer) (out retireResult, outErr error) {
	name := addr.String()
	fail := func(format string, a ...any) *cliframe.Error {
		return cliframe.Failf("%s", plainMsg(admin.RewordUnavailable(fmt.Sprintf(format, a...))))
	}
	// partial is a removal that did part of its work: one line naming the address the user typed and the cause in
	// plain words (the error behind it is never printed), then the command that finishes it.
	partial := func(cause string) *cliframe.Error {
		return cliframe.Failf("%s is partly deleted: %s", name, cause).WithHint(opts.again)
	}
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return retireResult{}, failErr(err)
	}
	if e := notSetUpErr(cfg, true); e != nil {
		return retireResult{}, e
	}
	servers := serverCount(cfg)
	credsPath, credsErr := credsFileFor(cfg, addr)
	if credsErr != nil {
		credsPath = ""
	}

	// (1) the guarded server removal. The user key comes from the directory record, so a record someone replaced
	// meanwhile is never deleted.
	announceTarget(cfg, env, stderr, opts.detail)
	adm, ctx, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg, env)
	if err != nil {
		note := ""
		if !opts.dryRun {
			note = "; nothing was changed"
		}
		return retireResult{}, failErrNote(err, note)
	}
	defer closeAdmin()
	limit := &stepLimit{cfg: cfg, cur: ctx}
	defer limit.close()
	stopped := false // an earlier delete wrote the retirement marker and stopped before the record was gone
	cancelled := 0   // how many of the earlier keys this run has cancelled
	defer func() {
		var e *cliframe.Error
		if !errors.As(outErr, &e) {
			return
		}
		if stopped || cancelled > 0 {
			c := *e
			c.Msg = trueKeysMsg(c.Msg, stopped, cancelled)
			e, outErr = &c, &c
		}
		if hint, slow := limit.hint(opts.again); slow {
			outErr = e.WithHint(hint)
		}
	}()
	rec, _, err := adm.Record(ctx, addr) // this one alone: other entries, however many, do not hold a removal up
	badRecord := errors.Is(err, admin.ErrDamaged)
	if err != nil && !badRecord {
		return retireResult{}, fail("%v; %s", err, ctl.NotRevoked)
	}
	// notCancelled is what a removal says when the key revocation failed.
	// err is the failure as the removal reports it, revokeErr the revocation's own error inside it.
	notCancelled := func(err, revokeErr error) error {
		if errors.Is(revokeErr, ctlkeys.ErrSigningKeyLost) {
			return failErr(revokeErr) // the key store's own error: / hint: lines
		}
		if apply.Unapplied(revokeErr) {
			return unappliedRevocation(name+" was not deleted:", opts.again)
		}
		if errors.Is(revokeErr, apply.ErrNotConfirmed) {
			if k, n, ok := apply.ConfirmCounts(revokeErr); ok {
				if miss := n - k; miss > 0 {
					return cliframe.Failf("%s was not deleted: %d of %d servers did not confirm its key was cancelled", name, miss, n).WithWrapAt(68).WithHint(opts.again)
				}
				return cliframe.Failf("%s was not deleted: %d servers took the cancellation but it could not be read back", name, n).WithHint(opts.again)
			}
			return fail("%v", err).WithHint(opts.again)
		}
		return fail("%v; %s", err, ctl.NotRevoked)
	}
	user := rec.User
	current := []string{user} // what the removal cancels: more than one only when the record is damaged
	// notFound is asked for only where there is nothing to remove: it reads the policy record.
	notFound := func() error {
		if err := policyDeleteHalfCreated(ctx, cfg, env, adm, addr, opts.create); err != nil {
			return err
		}
		return cliframe.Failf("no endpoint %s", name).WithHint(opts.list)
	}
	cleanup := false   // the server holds the leftovers of an interrupted removal that this run finishes
	vouched := false   // the keys are from what the administrator can trust, not from the record
	var more *moreKeys // why there may be other keys than those
	var lost []string  // the keys of a deleted endpoint, or the earlier keys of any other, that a server still accepts
	// notCancelledAgain is what a failed cancellation of lost says.
	notCancelledAgain := func(revokeErr error) error {
		if errors.Is(revokeErr, ctlkeys.ErrSigningKeyLost) {
			return failErr(revokeErr) // the key store's own error: / hint: lines
		}
		if errors.Is(revokeErr, apply.ErrNotConfirmed) {
			k, n, ok := apply.ConfirmCounts(revokeErr)
			if !ok {
				return fail("%v", revokeErr).WithWrap().WithHint(opts.again)
			}
			what := plural(len(lost), "the key", "the keys") + " of " + name
			if user != "" { // its current key is not among them
				what = plural(len(lost), "an earlier key", "earlier keys") + " of " + name
			}
			if apply.Unapplied(revokeErr) {
				return unappliedRevocation(what+" "+plural(len(lost), "is", "are")+" not cancelled:", opts.again)
			}
			msg := fmt.Sprintf("%s may not be cancelled: %d servers took the cancellation but it could not be read back", what, n)
			if miss := n - k; miss > 0 {
				msg = fmt.Sprintf("%s %s not cancelled yet: %d of %d servers did not confirm %s", what, plural(len(lost), "is", "are"), miss, n, plural(len(lost), "it", "them"))
			}
			return cliframe.Failf("%s", msg).WithWrapAt(68).WithHint(opts.again)
		}
		return fail("%v; nothing was revoked", revokeErr).WithWrap().WithHint(opts.again)
	}
	marker, found, serr := adm.RetiredMarker(ctx, addr)
	if serr != nil {
		return retireResult{}, fail("%v; nothing was revoked", serr).WithHint(opts.again)
	}
	stopped = user != "" && found && marker.IsPending()
	if user == "" {
		// No record. A run killed after the record was purged leaves the retirement marker pending, and maybe the lease
		// and the inbox stream. The same command finishes it (ADR 0088), with or without a creds file.
		state, marked, serr := adm.RetireStateUser(ctx, addr)
		if serr != nil {
			return retireResult{}, fail("%v; nothing was revoked", serr).WithHint(opts.again)
		}
		if !badRecord && state == "" {
			return retireResult{}, notFound()
		}
		left, eerr := adm.Exists(ctx, addr)
		if eerr != nil {
			return retireResult{}, fail("%v", eerr)
		}
		switch {
		case badRecord && state != store.RetiredFinal, state == admin.RetireUnsigned && (left || credsToMove(credsPath)):
			// A damaged record says nothing about the key that a removal has to revoke, and an unsigned entry in the retired
			// names proves no removal: the key comes from elsewhere.
			if current, more, err = removalKeys(ctx, cfg, env, adm, servers, addr, badRecord, marked); err != nil {
				return retireResult{}, err
			}
			user, vouched, stopped = current[0], true, true // it may be cancelled already
		default: // the key that a signed marker names is among the earlier keys
			cleanup = state == store.RetiredPending || left
		}
	}
	// Another change to the account may have undone the cancellation of a key of this address.
	keys, damaged, kerr := retireEarlierKeys(ctx, adm, addr, &marker)
	if kerr != nil {
		return retireResult{}, fail("%v: nothing was changed", kerr)
	}
	for _, k := range current { // the guarded removal cancels these
		delete(keys, k)
	}
	res := retireResult{}
	if slices.Contains(damaged, errNotListed) {
		res.again = fmt.Sprintf("MASH_ADMIN_TIMEOUT=%s %s", 10*limit.timeout(), opts.again)
		notFound = func() error {
			return cliframe.Failf("no endpoint %s, but %s", name, notAllChecked(addr)).WithWrap().WithHint(res.again)
		}
	}
	if res.again == "" || opts.dryRun { // else the command does not end as a success and says it then
		warnDamaged(stderr, addr, damaged)
	}
	if lost, kerr = stillAccepted(ctx, cfg, env, servers, keys, nil); kerr != nil {
		if errors.Is(kerr, ctlkeys.ErrSigningKeyLost) {
			return retireResult{}, failErr(kerr)
		}
		return retireResult{}, fail("%v: nothing was changed", kerr).WithWrap().WithHint(opts.again)
	}
	if user == "" && !cleanup && !credsToMove(credsPath) && len(lost) == 0 {
		return retireResult{}, notFound()
	}
	res.cancelledAgain, res.hadRecord = len(lost), user != ""
	res.cancelOnly = user == "" && len(lost) > 0 && !cleanup && !credsToMove(credsPath)
	if res.messages, res.hadInbox, err = adm.InboxCount(ctx, addr); err != nil {
		return retireResult{}, fail("%v", err)
	}
	unchanged := false // the run stopped before it cancelled the known keys
	// notAll ends a run that has cancelled every known key when there may be others, and a dry run that would. With stuck
	// the entry that the removal began is still there: it blocks the name, and the next run goes on from it.
	notAll := func(stuck bool) *cliframe.Error {
		if more.retired {
			return cliframe.Failf("%s %s deleted and its known %s cancelled, but %s, so it may have other keys, which no command can cancel now", name,
				map[bool]string{false: "is", true: "would be"}[opts.dryRun], plural(len(current), "key", "keys"), plainMsg(more.why)).WithWrapAt(68).WithHint(more.hint)
		}
		hint := more.hint
		if hint == "" {
			hint = opts.again
		}
		const left = ". The entry in the retired names that this removal wrote could not be taken away"
		if stuck && hint != hintLonger {
			hint = opts.again
		}
		if unchanged && stuck {
			return cliframe.Failf("%s was not deleted: %s, so it may have other keys; no key was cancelled%s", name, plainMsg(more.why), left).WithWrapAt(68).WithHint(hint)
		}
		if unchanged {
			return cliframe.Failf("%s was not deleted: %s, so it may have other keys; nothing was changed", name, plainMsg(more.why)).WithWrapAt(68).WithHint(hint)
		}
		format := "%s was not deleted: %s, so it may have other keys; the known %s cancelled and nothing else was changed: %s"
		if stuck {
			format = "%s was not deleted: %s, so it may have other keys; the known %s cancelled: %s" + left
		}
		keysAre := plural(len(current), "key is", "keys are")
		if opts.dryRun {
			format = "%s would not be deleted: %s, so it may have other keys; only the known %s be cancelled: %s"
			keysAre = plural(len(current), "key would", "keys would")
		}
		return cliframe.Failf(format, name, plainMsg(more.why), keysAre, strings.Join(current, ", ")).WithWrapAt(68).WithHint(hint)
	}
	if opts.dryRun && more != nil {
		return retireResult{}, notAll(false)
	}
	if opts.dryRun {
		res.planned = true
		return res, nil
	}
	// The generation of the policy in force is read once, before anything is asked or touched. Under a policy the
	// operator key writes the account, and its absence stops here. A deleted endpoint needs it for the keys to cancel.
	gen := 0
	if user != "" || len(lost) > 0 {
		var gerr error
		var pend *policyPendingError
		if gen, gerr = policyGenerationInForce(ctx, cfg, env, adm); errors.As(gerr, &pend) {
			return retireResult{}, &epBare{lines: []string{"not applied: " + name + ": " + pend.Error()}, hint: "mashctl policy apply --finish"}
		} else if errors.Is(gerr, errPolicyBucketUnset) {
			return retireResult{}, epErrOf(addr, "server", gerr.Error()).WithWrap()
		} else if gerr != nil {
			return retireResult{}, epErrOf(addr, "server", "cannot read the policy in force: "+admin.RewordUnavailable(config.Clean(gerr.Error()))+"; nothing was changed").WithWrap()
		}
		if gen > 0 {
			if err := policyDeleteStop(cfg, env); err != nil {
				return retireResult{}, err
			}
		}
	}
	if !opts.yes && !res.cancelOnly {
		err := opts.confirm(res.messages)
		limit.next() // the time a person took to answer does not count
		if err != nil {
			return retireResult{}, err
		}
	}
	// The policy lock is held from here until the directory record is gone, and is taken before the name's lock and the
	// key directory lock. A policy apply would otherwise restore an endpoint revoked but still listed.
	// A delete that read no policy in force reads again under the lock, as a create does: the plain revoke would leave
	// the key in a policy applied meanwhile (#2530). With no record and no key to cancel nothing was read.
	// What was read so far takes seconds, more on a slow link: from here each step has the whole time.
	ctx = limit.next()
	var (
		under   *policyAccount
		release func()
		herr    error
	)
	if gen == 0 && (user != "" || len(lost) > 0) {
		release, herr = policyHoldNone(ctx, cfg, env, adm)
	} else {
		under, release, herr = policyHoldDelete(ctx, cfg, env, adm, gen)
	}
	if herr != nil {
		if r := policyMeanwhile(addr, herr, opts.again); r != nil {
			return retireResult{}, r
		}
		cause := plainMsg(admin.RewordUnavailable(config.Clean(herr.Error())))
		if errors.Is(herr, context.DeadlineExceeded) {
			cause = "the policy lock was not free in time"
		}
		cause = strings.TrimSuffix(cause, "; nothing was changed")
		msg := fmt.Sprintf("%s was not deleted: %s; nothing was changed", name, cause)
		if user == "" { // deleted already: this run only finishes or repairs that
			msg = fmt.Sprintf("nothing was changed for %s: %s", name, cause)
		}
		return retireResult{}, cliframe.Failf("%s", msg).WithWrapAt(68).WithHint(opts.again)
	}
	defer release()
	// The keys a server still accepts are cancelled first: nothing else is touched unless that succeeds. gen was read
	// before the confirmation, and an apply may have stopped halfway since: the engine reads it again under the lock
	// before it writes. Under a policy the earlier keys of an endpoint that still has its record are not cancelled
	// here: they go into the guarded removal's own push, as a write before it would be refused where that push has
	// still to repair the account (#3029).
	// ours reads the earlier keys again, under the name's lock, and leaves in lost those of this endpoint: the issue record
	// may have given one to another endpoint since lost was made, and that key is left alone.
	ours := func(ctx context.Context, adm *admin.Admin) error {
		keys, unread, err := retireEarlierKeys(ctx, adm, addr, &marker)
		if err != nil {
			return err
		}
		if slices.Contains(unread, errNotListed) { // each of them by itself, then
			for _, k := range lost {
				if rec, found, err := adm.IssuedByKey(ctx, k); err != nil {
					return err
				} else if !found || rec.Address == addr.Flat() {
					keys[k] = time.Time{}
				}
			}
		}
		lost = slices.DeleteFunc(lost, func(k string) bool { _, mine := keys[k]; return !mine })
		return nil
	}
	if len(lost) > 0 && (under == nil || user == "") {
		var out proofBuffer
		var checkErr, revokeErr error
		ctx = limit.next()
		lerr := adm.WithNameLock(ctx, addr, func(ctx context.Context, l admin.NameLock) error {
			if err := ours(ctx, adm); err != nil {
				return err
			}
			if len(lost) == 0 {
				return nil
			}
			// A current key that would be refused below refuses here, before an earlier key is cancelled. Its warnings
			// come with the check that counts.
			if user != "" {
				if _, checkErr = revocationCovers(ctx, adm, cfg, env, servers, name, credsPath, current, retireRevokeNow(), io.Discard); checkErr != nil {
					return checkErr
				}
			}
			var cancel func(context.Context, func(string) time.Time) error // nil: the ordinary revocation
			if under != nil {
				cancel = func(ctx context.Context, at func(string) time.Time) error {
					p, n, err := under.cancel(ctx, addr, lost, latestFor(lost, at), l.Check)
					out.SetProof(p)
					res.putBack = n
					return err
				}
			}
			checkErr, revokeErr = revokeChecked(ctx, l, adm, cfg, env, servers, name, credsPath, lost, &out, stderr, cancel)
			return errors.Join(checkErr, revokeErr)
		})
		switch {
		case checkErr != nil:
			return retireResult{}, fail("%v", checkErr)
		case revokeErr != nil && under != nil && !errors.Is(revokeErr, ctlkeys.ErrApplyRunning) && !errors.Is(revokeErr, admin.ErrLockLost):
			what := plural(len(lost), "the key", "the keys") // under a policy only a deleted endpoint's are cancelled here
			return retireResult{}, policyCancelError(addr, revokeErr, what, len(lost), res.cancelOnly, operatorKeyFile(cfg, env), opts.again)
		case revokeErr != nil:
			return retireResult{}, notCancelledAgain(revokeErr)
		case lerr != nil:
			return retireResult{}, fail("%v: nothing was changed", lerr).WithWrap().WithHint(opts.again)
		case res.cancelOnly && len(lost) == 0:
			return retireResult{}, notFound()
		}
		cancelled = len(lost)
		res.cancelledAgain, res.proof = cancelled, out.proof
		printWarnings(out.String(), stderr)
		if res.cancelOnly { // nothing was confirmed, so a creds file that appeared meanwhile is left alone
			return res, nil
		}
		ctx = limit.next()
	}
	if cleanup {
		ctx = limit.next()
		if derr := adm.Deprovision(ctx, addr); derr != nil {
			return retireResult{}, partial(admin.CauseEarlierRemovalStuck)
		}
	}
	var revokeOut proofBuffer
	revokedOK := false // the revocation completed on every server
	if user != "" {
		// The user key is revoked inside the guarded removal, under the name's lock and only for the record it accepts:
		// a failed revocation removes nothing, a refused removal revokes nothing.
		var revokeErr, checkErr error
		// push is the engine's write under a policy, nil without one. It takes the endpoint out of the account and revokes
		// all the keys at one time.
		var push retirePush
		var users []string // the keys that this removal cancels
		revokeAll := func(ctx context.Context, l admin.NameLock, at func(string) time.Time) error {
			if push != nil {
				return push(ctx, users, latestFor(users, at), l.Check)
			}
			_, err := revokeUsers(ctx, cfg, env, servers, users, &revokeOut, at, l.Check)
			return err
		}
		recorder := adm
		var listErr error // the earlier keys could not be read again under the name's lock
		adm = adm.WithRevoker(func(ctx context.Context, l admin.NameLock, _ string) error {
			if beforeRetireRevoke != nil {
				beforeRetireRevoke()
			}
			if push != nil && more != nil && !more.retired {
				// A stop after the engine's write would leave the policy without an endpoint that still exists.
				unchanged = true
				return errMoreKeys
			}
			// Inside the guarded removal, under the name's lock, just before the revoke.
			users = slices.Clone(current)
			if under != nil && len(lost) > 0 {
				if err := ours(ctx, recorder); err != nil {
					listErr = err
					return err
				}
				users = append(users, lost...)
			}
			cerr, rerr := revokeChecked(ctx, l, recorder, cfg, env, servers, name, credsPath, users, &revokeOut, stderr,
				func(ctx context.Context, at func(string) time.Time) error { return revokeAll(ctx, l, at) })
			if cerr != nil {
				checkErr = cerr
				return cerr
			}
			if rerr != nil {
				revokeErr = rerr
				return fmt.Errorf("user key %s...: %w", ctl.ShortKey(current[0]), rerr)
			}
			revokedOK = true
			if more != nil && !more.retired {
				return errMoreKeys // before anything is removed
			}
			return nil
		})
		if afterRetireRead != nil {
			afterRetireRead()
		}
		// The server set is checked before the directory record, the lease or the inbox is touched: a short set
		// changes nothing.
		if err := checkServerSet(ctx, cfg, env, servers); err != nil {
			return retireResult{}, fail("%v; %s", err, ctl.NotRevoked)
		}
		ctx = limit.next()
		// remove is the guarded removal. A record that was damaged after it was read above gets a second try, for the keys
		// that other sources name; stop is the refusal of that try, which revoked nothing.
		var stop error
		remove := func() error {
			remover := adm
			if vouched {
				remover = adm.WithTrustedKey()
			}
			err := deprovisionIfUser(remover, ctx, addr, user)
			if vouched || revokedOK || !errors.Is(err, admin.ErrDamaged) {
				return err
			}
			_, marked, serr := adm.RetireStateUser(ctx, addr)
			if serr != nil {
				stop = fail("%v; %s", serr, ctl.NotRevoked)
				return stop
			}
			if current, more, err = removalKeys(ctx, cfg, env, adm, servers, addr, true, marked, user); err != nil {
				stop = err
				return stop
			}
			user, stopped = current[0], true
			ctx = limit.next()
			return deprovisionIfUser(adm.WithTrustedKey(), ctx, addr, user)
		}
		var err error
		if under != nil {
			// The removal runs inside the engine's write; the policy lock held above covers the purge.
			pd, runErr, perr := under.remove(ctx, addr, opts.again, func(p retirePush) error {
				push = p
				return remove()
			})
			if perr != nil {
				return retireResult{}, perr
			}
			err, res.policy = runErr, pd
			if pd != nil {
				revokeOut.SetProof(pd.proof)
			}
		} else {
			err = remove()
		}
		if stop != nil {
			return retireResult{}, stop
		}
		if errors.Is(err, errMoreKeys) {
			printWarnings(revokeOut.String(), stderr)
			return retireResult{}, notAll(!admin.IsRefusal(err))
		}
		if err != nil {
			if revokeErr != nil && errors.Is(err, admin.ErrLockLost) {
				msg := revokeErr.Error() + "; " + lostLockNotCancelled // checked right before the push: nothing was pushed
				if !errors.Is(revokeErr, admin.ErrLockLost) {          // lost during the revocation: servers may have it
					msg = "the lock of " + name + " was lost; " + lostLockNotConfirmed
				}
				// The marker of an earlier run stays, and so does this run's when it could not be deleted without the lock.
				if stopped || !admin.IsRefusal(err) {
					msg += "; the delete stays pending until it is run again"
				}
				return retireResult{}, fail("%s", msg).WithHint(opts.again)
			}
			if admin.IsRefusal(err) {
				if listErr != nil && errors.Is(err, listErr) {
					return retireResult{}, fail("%v: nothing was changed", listErr).WithWrap().WithHint(opts.again)
				}
				if checkErr != nil && errors.Is(err, checkErr) {
					return retireResult{}, fail("%v", checkErr)
				}
				if errors.Is(revokeErr, ctlkeys.ErrApplyRunning) { // the lock was never taken: nothing was revoked
					return retireResult{}, cliframe.Failf("%s was not deleted: %v; nothing was changed", name, ctlkeys.ErrApplyRunning).WithWrapAt(68).WithHint(opts.again)
				}
				if gen > 0 && revokeErr != nil && errors.Is(err, revokeErr) && !errors.Is(revokeErr, ctlkeys.ErrSigningKeyLost) {
					return retireResult{}, policyDeleteError(addr, revokeErr, len(users)-1, operatorKeyFile(cfg, env), opts.again)
				}
				if revokeErr != nil && errors.Is(err, revokeErr) {
					return retireResult{}, notCancelled(err, revokeErr)
				}
				return retireResult{}, fail("%v: nothing was changed", err)
			}
			if admin.IsPartial(err) && errors.Is(err, admin.ErrRetiredFull) {
				return retireResult{}, cliframe.Failf("%s is partly deleted: its key is cancelled, but the retired names are full; raise the max bytes of KV_%s and delete it again", name, store.RetiredBucket).WithWrapAt(68).WithHint(opts.again)
			}
			if admin.IsPartial(err) {
				cause, _ := admin.PartialCause(err)
				return retireResult{}, partial(cause)
			}
			if !revokedOK {
				said := ctl.NotRevoked
				if errors.Is(err, admin.ErrLockLost) {
					said = lostLockNotCancelled
				}
				return retireResult{}, fail("%v; %s", err, said).WithHint(opts.again)
			}
			return retireResult{}, partial(admin.CauseUnknown)
		}
		res.proof, res.keys = revokeOut.proof, len(current)
		if under != nil {
			res.cancelledAgain = len(lost) // less any the issue record has given to another endpoint meanwhile
			if res.policy != nil {
				res.putBack = res.policy.putBack
			}
		}
		printWarnings(revokeOut.String(), stderr)
	}

	// (2) the creds file, last, renamed aside; a symlink or anything but a regular file is left alone.
	if credsPath != "" {
		fi, err := os.Lstat(credsPath)
		archive := false
		switch {
		case errors.Is(err, os.ErrNotExist):
			// A crash after the rename leaves the creds at a staging name; rerunning finishes it.
			left, lerr := leftovers(credsPath)
			if lerr != nil {
				return retireResult{}, partial("its creds file was not moved")
			}
			archive = len(left) > 0
		case err != nil:
			return retireResult{}, partial("its creds file was not moved")
		case !fi.Mode().IsRegular():
			return retireResult{}, partial("its creds path is not a file")
		default:
			archive = true
		}
		if archive {
			final, err := archiveNoReplace(credsPath, credsPath+".deleted")
			if err != nil {
				return retireResult{}, partial("its creds file was not moved")
			}
			res.renamedTo = final
		}
	}
	if user == "" && !cleanup && res.renamedTo == "" && res.cancelledAgain == 0 {
		return retireResult{}, notFound()
	}
	if more != nil {
		if res.renamedTo != "" {
			fmt.Fprint(stderr, keptMarkerLine(res.renamedTo))
		}
		return retireResult{}, notAll(false)
	}
	return res, nil
}

// lostLockNotCancelled is what a delete that lost the name lock says of the current key: another administrator may
// have cancelled it since, so it says only what this run did not do.
const lostLockNotCancelled = "this run did not cancel the current key"

// lostLockNotConfirmed is what it says when the lock was lost while the revocation was running.
const lostLockNotConfirmed = "this run could not confirm that the current key is cancelled"

// trueKeysMsg is msg, a refusal, made true for a delete that has cancelled so many earlier keys, or that finishes one
// that was stopped: that one may have cancelled the current key already, so nothing says that it is still valid.
// lostLockNotCancelled and lostLockNotConfirmed get the earlier keys that were cancelled put before them.
func trueKeysMsg(msg string, stopped bool, cancelled int) string {
	if cancelled == 0 {
		if stopped {
			msg = strings.ReplaceAll(msg, ctl.NotRevoked, "nothing was revoked")
		}
		return msg
	}
	only := "only " + plural(cancelled, "an earlier key was", "earlier keys were") + " cancelled"
	keys := only
	if !stopped {
		keys += "; the current key is still valid"
	}
	return strings.NewReplacer(ctl.NotRevoked, keys, lostLockNotCancelled, only+"; "+lostLockNotCancelled,
		lostLockNotConfirmed, strings.TrimPrefix(only, "only ")+"; "+lostLockNotConfirmed,
		"nothing was changed", only, "nothing was revoked", only, "nothing was pushed", only).Replace(msg)
}

// credsToMove says whether delete has a creds file to set aside (or to refuse) at path, or the staged copy of one.
func credsToMove(path string) bool {
	if path == "" {
		return false
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return true
	}
	left, err := leftovers(path)
	return err != nil || len(left) > 0
}

// archiveHook is a test seam: called by archiveNoReplace right after it has taken ownership of src (renamed it to
// a unique src+".deleting.<id>" name) and before it reads it, so a test can replace src at that moment. Nil in
// production.
var archiveHook func()

// renameHook is a test seam: called by archiveNoReplace between its Lstat of src and the rename of src to its
// staging name, so a test can swap the file at src at that moment. Nil in production.
var renameHook func()

var stageSeq atomic.Uint64

// stageName is a staging name for src that no other attempt uses: the process id, a counter and random bytes.
func stageName(src string) string {
	var r [6]byte
	rand.Read(r[:])
	return fmt.Sprintf("%s.deleting.%d.%d.%x", src, os.Getpid(), stageSeq.Add(1), r)
}

// stagedSuffix matches what follows src+".deleting." in a name stageName makes: pid, counter, 12 hex digits.
var stagedSuffix = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9a-f]{12}$`)

// leftovers lists the staging files of src, the names stageName makes, left by interrupted or running attempts,
// sorted. Any other file with the src+".deleting." prefix is not ours and is left alone.
// A directory that cannot be listed is an error, not "none": a staged creds file may be in it. A missing one has none.
func leftovers(src string) ([]string, error) {
	ents, err := os.ReadDir(filepath.Dir(src))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cannot list %s to look for staged creds files: %w", filepath.Dir(src), err)
	}
	pre := filepath.Base(src) + ".deleting."
	var out []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), pre) && stagedSuffix.MatchString(strings.TrimPrefix(e.Name(), pre)) {
			out = append(out, filepath.Join(filepath.Dir(src), e.Name()))
		}
	}
	return out, nil
}

// archiveNoReplace sets src aside at dest as a marker that keeps the endpoint's name and its JWT block and no key:
// a new file, never replacing an existing one (dest, then dest.1 to dest.100), with src's mode bits, written, synced
// and its directory synced before the creds file is removed. It returns the marker's path.
//
// It first takes ownership of src with an atomic rename to a name unique to this attempt,
// src+".deleting.<pid>.<n>.<random>", which no other attempt uses, so a rename never overwrites a file. It reads,
// stats and removes only that file, never src again, so a creds file put at src meanwhile is neither read nor
// removed. After the rename it checks that the file it took is the one it examined (os.SameFile); if src was
// replaced between the Lstat and the rename, the replacement is put back at src (never overwriting) and nothing is
// archived or removed. Staging files left by an interrupted run (the names stageName makes, regular files only) are each claimed by a
// rename to a fresh unique name, which only one attempt can win, and archived first, each to its own marker; if src
// is then missing, the last of those markers' path is returned, otherwise src is archived too and its marker's path
// is returned. If every name is taken, or the marker cannot be made durable, the half marker is deleted and src is
// restored, or left under its staging name if the name src was taken meanwhile (a retry finds it). The seed may
// remain in disk blocks after removal.
func archiveNoReplace(src, dest string) (string, error) {
	left := ""
	staged, err := leftovers(src)
	if err != nil {
		return "", err
	}
	for _, l := range staged {
		fi, err := os.Lstat(l)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("%s is not a file", l)
		}
		claimed := stageName(src)
		if err := os.Rename(l, claimed); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // another attempt took it
			}
			return "", err
		}
		m, err := archiveOwned(src, claimed, dest)
		if err != nil {
			return "", err
		}
		left = m
	}
	fi, err := os.Lstat(src)
	if err != nil {
		if left != "" && errors.Is(err, os.ErrNotExist) {
			return left, nil
		}
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", src)
	}
	own := stageName(src)
	if renameHook != nil {
		renameHook()
	}
	if err := os.Rename(src, own); err != nil {
		return "", err
	}
	ownInfo, err := os.Lstat(own)
	if err != nil {
		restoreOwnership(own, src)
		return "", err
	}
	if !os.SameFile(fi, ownInfo) {
		restoreOwnership(own, src)
		return "", fmt.Errorf("%s changed while it was being moved; nothing was removed", src)
	}
	if !ownInfo.Mode().IsRegular() {
		restoreOwnership(own, src)
		return "", fmt.Errorf("%s is not a regular file", src)
	}
	if archiveHook != nil {
		archiveHook()
	}
	m, err := archiveOwned(src, own, dest)
	if err != nil {
		restoreOwnership(own, src)
		return "", err
	}
	return m, nil
}

// restoreOwnership puts own back at src, only if src does not exist: a hard link fails if src is taken, so a
// replacement is never clobbered. If src is taken, or the filesystem refuses hard links, own stays where it is for a
// retry to find: a rename after an existence check could overwrite a file put at src in between.
func restoreOwnership(own, src string) {
	if err := os.Link(own, src); err == nil {
		os.Remove(own)
	}
}

// archiveOwned writes the marker for the creds file own (named src in errors) at the first free name of dest, dest.1
// to dest.100, and removes own once the marker is durable. On failure own is left where it is.
func archiveOwned(src, own, dest string) (string, error) {
	fi, err := os.Stat(own)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(own)
	if err != nil {
		return "", err
	}
	marker := jwtBlock(raw)
	for i := 0; i <= 100; i++ {
		d := dest
		if i > 0 {
			d = fmt.Sprintf("%s.%d", dest, i)
		}
		out, err := os.OpenFile(d, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", err
		}
		if err := writeMarkerAndRemove(own, out, marker, fi.Mode().Perm()); err != nil {
			return "", err
		}
		return d, nil
	}
	return "", fmt.Errorf("could not archive %s: %s and %s.1 to %s.100 all exist; nothing was moved", src, dest, dest, dest)
}

// jwtBlock is the JWT block of a creds file, from the BEGIN line through the END line with a trailing newline, or
// nil when there is none. It copies by whitelist: only lines of the JWT alphabet between the two marker lines.
func jwtBlock(creds []byte) []byte {
	var out []byte
	in := false
	for _, l := range strings.Split(string(creds), "\n") {
		l = strings.TrimRight(l, "\r ")
		switch {
		case !in && l == "-----BEGIN NATS USER JWT-----":
			in = true
			out = append(out[:0], l...)
			out = append(out, '\n')
		case in && l == "------END NATS USER JWT------":
			return append(append(out, l...), '\n')
		case in:
			if l == "" || strings.Trim(l, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.=") != "" {
				return nil
			}
			out = append(out, l...)
			out = append(out, '\n')
		}
	}
	return nil
}

// syncFile flushes a file to stable storage; a variable so tests can make it fail.
var syncFile = func(f *os.File) error { return f.Sync() }

// syncDir fsyncs a directory so a created or removed entry is durable. Filesystems that cannot fsync a
// directory (EINVAL, ENOTSUP, ENOSYS) are not an error.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) {
		return nil
	}
	return err
}

// writeMarkerAndRemove writes marker into out, makes it durable (file, then its directory), and only then removes
// own, the creds file archiveNoReplace took ownership of. On any failure before removal the half-written marker is
// deleted and own is left in place.
func writeMarkerAndRemove(own string, out *os.File, marker []byte, mode os.FileMode) error {
	fail := func(err error) error {
		out.Close()
		os.Remove(out.Name())
		return err
	}
	if _, err := out.Write(marker); err != nil {
		return fail(err)
	}
	if err := out.Chmod(mode); err != nil {
		return fail(err)
	}
	if err := syncFile(out); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		os.Remove(out.Name())
		return err
	}
	dir := filepath.Dir(out.Name())
	if err := syncDir(dir); err != nil {
		os.Remove(out.Name())
		return err
	}
	if err := os.Remove(own); err != nil {
		return err
	}
	// Best effort: the marker is already durable, and failing here must not make the caller delete it.
	_ = syncDir(dir)
	return nil
}
