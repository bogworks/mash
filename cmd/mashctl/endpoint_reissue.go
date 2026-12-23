package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/joinfile"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

const endpointReissueUsage = `Usage: mashctl endpoint reissue <address> [--out PATH] [--public-key PATH]
       [--dry-run] [--json]
  address            the endpoint, as owner.group.name
  --out PATH         write a join file for another machine and install
                     nothing here
  --public-key PATH  sign this public key; needs --out
  --dry-run          print what would change, and change nothing
  --json             print the result as JSON
  With no option the key pair is made here and <address>.creds in the config
  folder is replaced.
  The old key is cancelled on every server before anything is removed. A run
  that was stopped is finished by running the same command again. Only one
  reissue of an address runs at a time.
Example:
  mashctl endpoint reissue acme.demo.bob
  mashctl endpoint reissue acme.demo.bob --out acme.demo.bob.join
`

var endpointReissueSpec = epSpec{
	name: "reissue", usage: endpointReissueUsage, flags: []string{"--dry-run"}, values: []string{"--out", "--public-key"},
	min: 1, max: 1, need: "the endpoint address (owner.group.name)", check: checkIssueArgs,
}

// errEpBusy is returned by epLock when the lock stayed held for epLockWait.
var errEpBusy = errors.New("lock busy")

// epLockWait is how long epLock waits for a lock held by another run.
var epLockWait = 10 * time.Second

// errEpOldLock is returned by epLock when a directory is at the lock path: a lock left or held by an older mash.
var errEpOldLock = errors.New("lock is a directory")

// epLockPath is the lock of the output at outPath: the file beside the endpoint's creds path, else, with no config
// directory, beside the output file.
func epLockPath(cfg config.Config, addr sap.Address, outPath string) string {
	if cp, err := credsFileFor(cfg, addr); err == nil {
		return cp + ".lock"
	}
	return outPath + ".lock"
}

// epBusyDetail is the reissue_busy refusal text of reissue.
func epBusyDetail(addr sap.Address, lockPath string, oldDir bool) string {
	return epHeldDetail("another reissue of "+addr.String(), "no reissue is running", lockPath, oldDir)
}

// epHeldDetail says that the lock is held: by names the holder, idle the condition for removing an older mash's
// directory. The info line in the lock file is read for the message only.
func epHeldDetail(by, idle, lockPath string, oldDir bool) string {
	if oldDir {
		return fmt.Sprintf("%s holds the lock, or an older mash left the directory %s; if %s, remove it once", by, lockPath, idle)
	}
	head := by + " holds the lock"
	if b, err := os.ReadFile(lockPath); err == nil {
		f := map[string]string{}
		for _, kv := range strings.Fields(string(b)) {
			if k, v, ok := strings.Cut(kv, "="); ok {
				f[k] = v
			}
		}
		if f["pid"] != "" && f["host"] != "" {
			head += fmt.Sprintf(" (pid %s on %s)", f["pid"], f["host"])
		}
	}
	return head + "; the lock is released when that run ends or is killed; run this again later"
}

// runEndpointReissue is `mashctl endpoint reissue`.
func runEndpointReissue(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	if helpAsked(args) {
		fmt.Fprint(stdout, endpointReissueUsage)
		return 0
	}
	in, err := parseEpInput(endpointReissueSpec, args)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonRequested(args))
	}
	t, res, err := epReissue(&in, env, lookup, stderr)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, headlined(err, t.outPath, in.values["--public-key"]), in.json)
	}
	epPrint(stdout, "reissue", t, res, g.Detail, in.json)
	return 0
}

// epReissue gives the endpoint new credentials, or with --dry-run checks that it could.
func epReissue(in *epInput, env func(string) string, lookup config.Lookup, stderr io.Writer) (epTarget, epResult, error) {
	addr, dry := in.addr, in.flags["--dry-run"]
	t, err := epLoadTarget("reissue", in, env, lookup)
	if err != nil {
		return t, epResult{}, err
	}
	cfg, outPath, pub := t.cfg, t.outPath, t.pub
	servers := serverCount(cfg)
	refuse := func(r *epRefusal) (epTarget, epResult, error) { return t, epResult{}, r.err(addr) }
	if t.join {
		// A join file is never written over a file. The one exception is the file of a killed run (below): its key is
		// staged beside it, or for a supplied key the rotation marker vouches for it.
		_, perr := os.Lstat(outPath + ".pending")
		ours := t.makeKey && perr == nil
		if !t.makeKey {
			_, ours = epMarkedJoin(outPath, pub, addr)
		}
		if !ours {
			if ref := epPathFree(outPath); ref != nil {
				return refuse(ref)
			}
		}
	}
	keys, acct, err := epAccountOf(cfg, env)
	if err != nil {
		return refuse(&epRefusal{"no_account_key", err.Error()})
	}
	announceTarget(cfg, env, stderr, in.detail)
	adm, ctx, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg)
	if err != nil {
		return t, epResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; nothing was changed")
	}
	defer closeAdmin()

	proof := &revokeProof{}
	restored, cancelled := new(bool), new(int)
	run := epRun{proof: proof, restored: restored, cancelled: cancelled, ctx: ctx, adm: adm, cfg: cfg, env: env, servers: servers, keys: keys, acct: acct, stderr: stderr,
		base: t.base, join: t.join, again: t.again}
	failed := func(f *epFail) (epTarget, epResult, error) {
		e := f.err(addr)
		if f.again && f.hint == "" {
			e = e.WithHint(t.again)
		}
		return t, epResult{}, e
	}
	if f := run.preflight(addr); f != nil {
		return failed(f)
	}

	resume := false      // --public-key names the directory's key and a matching rotation marker is there
	var cutoff time.Time // of the supplied key (epRevokedFor)
	if !t.makeKey {
		// The supplied key is never signed (or re-signed, in the resume and restore cases of epKeyUnchanged, where it
		// is the directory's current key) while the account JWT revokes it. A refusal here leaves any marker as it is.
		rev, rerr := run.readToSign(addr, pub)
		after, f := epKeyRevokedFail(ctx, adm, addr, pub, rev, rerr)
		if f != nil {
			return failed(f)
		}
		cutoff = after
		ref, res, err := epKeyUnchanged(ctx, adm, addr, pub, outPath)
		if err != nil {
			return t, epResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
		} else if ref != nil {
			return refuse(ref)
		}
		resume = res
		if t.join && !resume { // the endpoint has another key now: the file is not this run's
			if ref := epPathFree(outPath); ref != nil {
				return refuse(ref)
			}
		}
		if ref, err := epIssuedRefusal(ctx, adm, addr, pub); err != nil {
			return t, epResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
		} else if ref != nil {
			return refuse(ref)
		}
		// Refused here, nothing has been written. A run that only has its marker left to remove records nothing.
		if iat, ok := epMarkedJoin(outPath, pub, addr); !ok || !enroll.IssuedLater(iat, cutoff) {
			if err := adm.CheckIssuedRoom(ctx, pub); err != nil {
				if f := epNoRoomFail(err, pub, "", false); f != nil {
					return failed(f)
				}
				return t, epResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
			}
		}
	}
	if dry {
		if f := run.policyStop(); f != nil {
			return failed(f)
		}
		return t, epResult{planned: true}, nil
	}

	if err := checkServerSet(ctx, cfg, env, servers); err != nil {
		return t, epResult{}, cliframe.Failf("%v", err).WithHint("mashctl doctor")
	}
	if serr := epSigningCheck(keys); serr != nil {
		return t, epResult{}, serr
	}
	userPub, acked, f := run.reissue(addr, t.makeKey, pub, outPath, resume, cutoff)
	if f != nil {
		return failed(f)
	}
	// The old key is cancelled, by this run or by the run it finishes, except where run.restored says none was.
	return t, epResult{userPub: userPub, acked: acked, proof: *proof, rotated: !*restored, cancelledAgain: *cancelled}, nil
}

// epMarker is what the rotation marker <out>.pending holds: the public key being rotated to and the address, and for
// the restore case (the directory already named the key) a third line, so that the rerun of a stopped run knows that
// nothing was cancelled.
func epMarker(pub string, addr sap.Address, restore bool) []byte {
	m := pub + "\n" + addr.String() + "\n"
	if restore {
		m += "restore\n"
	}
	return []byte(m)
}

// epMarkerMatches reports whether the marker file for outPath names pub and addr, and whether it marks a restore.
func epMarkerMatches(outPath, pub string, addr sap.Address) (ok, restore bool) {
	fi, err := os.Lstat(outPath + ".pending")
	if err != nil || !fi.Mode().IsRegular() {
		return false, false
	}
	b, err := os.ReadFile(outPath + ".pending")
	if err != nil {
		return false, false
	}
	restore = bytes.Equal(b, epMarker(pub, addr, true))
	return restore || bytes.Equal(b, epMarker(pub, addr, false)), restore
}

// epMarkedJoin reports whether the file at outPath is the join file of an earlier run for the supplied key pub: the
// rotation marker names pub and addr, and the file holds a credential of both, issued at iat.
func epMarkedJoin(outPath, pub string, addr sap.Address) (iat int64, ok bool) {
	if marked, _ := epMarkerMatches(outPath, pub, addr); !marked {
		return 0, false
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		return 0, false
	}
	defer clear(raw)
	j, err := joinfile.Parse(raw)
	if err != nil {
		return 0, false
	}
	uc, err := jwt.DecodeUserClaims(j.UserJWT)
	if err != nil || uc.Subject != pub || uc.Name != addr.String() {
		return 0, false
	}
	return uc.IssuedAt, true
}

// epKeyUnchanged is the refusal key_unchanged when pub is the key the directory already names for addr: enroll.Reissue
// revokes nothing then, so old credentials would stay usable. Two exceptions go on: the restore case, when the key's
// issue record is missing or has a malformed issued_at (giving the current key records it again), and a verified
// resume (resume is true), when <outPath>.pending names this same key and address: an earlier run switched the
// directory to the key and was stopped before it wrote the JWT, so the rerun writes it.
func epKeyUnchanged(ctx context.Context, adm *admin.Admin, addr sap.Address, pub, outPath string) (ref *epRefusal, resume bool, err error) {
	cur, _, err := adm.UserOf(ctx, addr)
	if err != nil || cur != pub {
		return nil, false, err
	}
	if ok, _ := epMarkerMatches(outPath, pub, addr); ok {
		return nil, true, nil
	}
	if _, found, err := adm.IssuedByKey(ctx, pub); err != nil || !found {
		return nil, false, err // no record: the restore case
	}
	_, _, err = adm.IssuedHistoryByKey(ctx, pub)
	var bad *admin.MalformedIssuedAtError
	if errors.As(err, &bad) {
		return nil, false, nil
	}
	var incomplete *admin.IncompleteHistoryError
	if err != nil && !errors.As(err, &incomplete) {
		return nil, false, err
	}
	return &epRefusal{"key_unchanged", "the public key is already this endpoint's key, so nothing would be rotated; make a new key with: mash key create --out NAME.seed"}, false, nil
}

// epRevokeNow is the clock for the revocation time of a reissue: the future-issued check and the revocation use one
// reading of it. A test replaces it.
var epRevokeNow = time.Now

// epStagedPub is the public key of the seed in the pending file, or "" when there is none or it holds no seed.
func epStagedPub(pending string) string {
	b, err := ctlkeys.ReadOwnedFile(pending, "staged seed")
	if err != nil {
		return ""
	}
	defer clear(b)
	kp, err := nkeys.FromSeed(bytes.TrimSpace(b))
	if err != nil {
		return ""
	}
	defer kp.Wipe()
	pub, _ := kp.PublicKey()
	return pub
}

// epCheckCreds checks that the creds file at path, when there is one, is the current creds of addr: its JWT is a user
// JWT named for addr, its subject is the seed's public key and (unless staged) the directory's user key, and the
// account that signed it is the one the record names. staged means a staged key already is the directory's key (an
// earlier run was stopped after the directory moved), so the file still holds the previous key. No file is fine.
func epCheckCreds(path string, addr sap.Address, dirUser, dirAcct string, staged bool) *epFail {
	unreadable := func(why string) *epFail {
		return &epFail{refused: true, code: "creds_unreadable", detail: fmt.Sprintf("the creds file %s exists but %s; nothing was changed", path, why), hint: fmt.Sprintf("mv %s %s.old", path, path)}
	}
	raw, err := ctlkeys.ReadOwnedFile(path, "creds file")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &epFail{refused: true, code: "creds_unreadable", detail: fmt.Sprintf("%v; nothing was changed", err), hint: fmt.Sprintf("mv %s %s.old", path, path)}
	}
	defer clear(raw)
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return unreadable("holds no readable JWT")
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return unreadable("holds a JWT that is not a user JWT")
	}
	kp, err := jwt.ParseDecoratedUserNKey(raw)
	if err != nil {
		return unreadable("holds no readable user seed")
	}
	defer kp.Wipe()
	seedPub, err := kp.PublicKey()
	if err != nil {
		return unreadable("holds no readable user seed")
	}
	issuer := uc.IssuerAccount
	if issuer == "" {
		issuer = uc.Issuer
	}
	why := ""
	switch {
	case uc.Name != addr.String():
		why = fmt.Sprintf("its JWT is named %q, not %s", uc.Name, addr)
	case uc.Subject != seedPub:
		why = "its JWT and its seed are for different keys"
	case !staged && uc.Subject != dirUser:
		why = "its key is not the key the directory names for this endpoint"
	case issuer != dirAcct:
		why = "its JWT was signed for another account than the one the directory names"
	}
	if why == "" {
		return nil
	}
	return &epFail{refused: true, code: "creds_mismatch", detail: fmt.Sprintf("the creds file %s is not this endpoint's current creds: %s; nothing was changed", path, why), hint: fmt.Sprintf("mv %s %s.old", path, path)}
}

// epRun is what one reissue needs: the open admin connection, the keys and the server settings.
type epRun struct {
	ctx      context.Context
	adm      *admin.Admin
	cfg      config.Config
	env      func(string) string
	servers  int
	keys     *ctlkeys.Authority
	acct     string
	stderr   io.Writer
	base     joinBase     // the servers and CA of a join file
	join     bool         // --out: the output is a join file and nothing is installed here
	again    string       // the command that finishes a run that did part of its work
	proof    *revokeProof // set by the revoke hook: the servers the revocation was proved on
	restored *bool        // set when no key is cancelled: the supplied key was already the endpoint's, or a create was stopped

	cancelled *int // set by the revoke hook: the earlier keys that were cancelled again

	read    map[string]apply.KeyRevocationTimes // what readToSign read, by key
	listErr error                               // why readToSign could not list the earlier keys
}

// epEarlierKeys lists the earlier keys for a reissue (earlierKeys); a test replaces it.
var epEarlierKeys = earlierKeys

// readToSign reads how the account JWT revokes pub, the key to be signed. The same read asks about the earlier keys of
// addr and keeps the answers on the run, so that a reissue reads once: there is no time for a second read before the
// revocation. When the earlier keys cannot be listed, pub is read alone and the error is kept: reissue then says that
// they were not checked, and cancels none of them.
func (r *epRun) readToSign(addr sap.Address, pub string) (apply.KeyRevocationTimes, error) {
	var earlier []string
	keys, _, err := epEarlierKeys(r.ctx, r.adm, addr, nil, pub)
	if err != nil {
		r.listErr = err
	} else {
		earlier = slices.Sorted(maps.Keys(keys))
	}
	read, err := signingRevokedAt(r.ctx, r.cfg, r.env, r.servers, pub, earlier)
	if err != nil {
		return apply.KeyRevocationTimes{}, err
	}
	r.read = read
	return read[pub], nil
}

// epKeyLockWait is how long a reissue waits for the key directory lock before it starts, as a revocation waits.
const epKeyLockWait = 5 * time.Second

// epApplyRunning is the answer of a reissue refused because a policy apply holds the key directory lock.
func epApplyRunning() *epFail {
	return &epFail{code: "apply_running", wrap: true, again: true,
		detail: "not reissued: " + ctlkeys.ErrApplyRunning.Error() + "; nothing was changed"}
}

// epBeforeRevokeCheck is a test seam called inside the revoke hook, under the name's lock, before its future-issued check.
var epBeforeRevokeCheck func()

// epWithout is keys without any of drop.
func epWithout(keys []string, drop ...string) []string {
	return slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return slices.Contains(drop, k) })
}

// epFutureIssuedError is the revoke hook's refusal of a key whose issue history is dated after the revocation time.
type epFutureIssuedError struct{ err error }

func (e *epFutureIssuedError) Error() string { return e.err.Error() }
func (e *epFutureIssuedError) Unwrap() error { return e.err }

// preflight is the checks before a reissue changes anything: the address is not burned and has a directory record.
func (r epRun) preflight(addr sap.Address) *epFail {
	burned, err := r.adm.IsBurned(r.ctx, addr)
	if err != nil {
		return &epFail{code: "server", detail: admin.RewordUnavailable(err.Error())}
	}
	if burned {
		return &epFail{refused: true, code: enroll.CodeKeyRetired, detail: fmt.Sprintf("endpoint %s was retired and its address is never reassigned", addr)}
	}
	switch _, _, err := r.adm.UserOf(r.ctx, addr); {
	case errors.Is(err, admin.ErrNoRecord):
		return &epFail{refused: true, code: "endpoint_missing", detail: ""}
	case err != nil:
		return &epFail{code: "server", detail: admin.RewordUnavailable(err.Error())}
	}
	return nil
}

// reissue gives addr a new key and writes the result: with makeKey the key is made on this host and replaces the creds
// file at outPath, else pub is signed and the JWT is written new to outPath. cutoff is epRevokedFor's for a supplied pub;
// that of a staged key is read here. It returns the new user public key.
func (r epRun) reissue(addr sap.Address, makeKey bool, pub, outPath string, resume bool, cutoff time.Time) (string, int, *epFail) {
	var seed []byte
	pending := outPath + ".pending"
	// One reissue at a time per endpoint, in every key mode: enroll.Reissue and the write of the output file are one
	// step, so two runs cannot rotate the server key twice or leave the output on a key that is already revoked. The
	// lock is a file beside the endpoint's creds path (keyed by the address), held with flock; with no config
	// directory it sits beside the output file.
	lockPath := epLockPath(r.cfg, addr, outPath)
	if err := epPrepDir(filepath.Dir(lockPath)); err != nil {
		return "", 0, &epFail{code: "write", detail: fmt.Sprintf("the directory for the lock is not usable: %v; nothing was changed", err)}
	}
	unlock, lerr := epLock(lockPath)
	if errors.Is(lerr, errEpBusy) || errors.Is(lerr, errEpOldLock) {
		return "", 0, &epFail{refused: true, code: "reissue_busy", detail: epBusyDetail(addr, lockPath, errors.Is(lerr, errEpOldLock))}
	}
	if lerr != nil {
		return "", 0, &epFail{code: "write", detail: fmt.Sprintf("cannot take the lock %s: %v; nothing was changed", lockPath, lerr)}
	}
	defer unlock()
	old, dirAcct, uerr := r.adm.UserOf(r.ctx, addr)
	if errors.Is(uerr, admin.ErrNoRecord) {
		return "", 0, &epFail{refused: true, code: "endpoint_missing", detail: ""}
	}
	if uerr != nil {
		return "", 0, &epFail{code: "server", detail: admin.RewordUnavailable(uerr.Error())}
	}
	rotating := true // the directory key will be revoked: false for a resume, which only writes the output
	written := false // the join file already holds this key: an earlier run wrote it and was stopped
	replace := false // it holds this key with a credential that a renewal cancelled since: it is written again
	if makeKey {
		// The creds file is checked under the lock, before anything is staged or revoked: a file that is not this
		// endpoint's current creds is never overwritten.
		stagedPub := epStagedPub(pending)
		if stagedPub != "" {
			// A staged key that the account JWT has revoked can never be used: refuse before anything changes.
			rev, err := r.readToSign(addr, stagedPub)
			revoked, after, unsure, rerr := epRevokedBy(r.ctx, r.adm, addr, stagedPub, rev, err)
			if rerr != nil {
				return "", 0, &epFail{code: "revocation_unknown", detail: fmt.Sprintf("cannot tell whether the staged key %s is revoked: %v; nothing was changed", pending, rerr)}
			}
			if unsure != epSure {
				detail, hint := epStagedUnsure(r.cfg, addr, pending, unsure)
				return "", 0, &epFail{refused: true, code: "staged_key_revoked", detail: detail, hint: hint, wrap: unsure.noRoom()}
			}
			if revoked {
				return "", 0, &epFail{refused: true, code: "staged_key_revoked", detail: fmt.Sprintf("the staged key %s was revoked", pending), hint: "rm " + pending}
			}
			cutoff = after
		}
		staged := stagedPub != "" && stagedPub == old
		if r.join {
			// Nothing is installed here: the join file is the output, and only the staged key of a killed run may
			// have written it already.
			if _, serr := os.Lstat(outPath); serr == nil {
				have, iat, herr := epOutUser(outPath, addr, true)
				if herr != nil || !staged || have != stagedPub {
					return "", 0, &epFail{refused: true, code: "file_exists", detail: fmt.Sprintf("%s already exists", echo.Path(outPath))}
				}
				written = enroll.IssuedLater(iat, cutoff)
				replace = !written
			}
		} else if f := epCheckCreds(outPath, addr, old, dirAcct, staged); f != nil {
			return "", 0, f
		}
		rotating = !staged
		if staged {
			// An earlier run moved the directory to the staged key. A reissue cancelled the old key first; a stopped
			// create leaves the same files and cancelled nothing. The key's issue record tells them apart, and is read
			// here because this run records the key again, as a rotation.
			rec, found, err := r.adm.IssuedByKey(r.ctx, stagedPub)
			if err != nil {
				return "", 0, &epFail{code: "server", detail: admin.RewordUnavailable(err.Error())}
			}
			*r.restored = !found || rec.EffectivePurpose() != store.PurposeRotation
		}
	} else {
		// A run that held the lock before this one may have written the file: check again under the lock, before the
		// server key is rotated, so a refusal here changes nothing.
		// The one file that may be there is the one an earlier run of this command wrote before it was stopped.
		if _, serr := os.Lstat(outPath); serr == nil {
			iat, ours := epMarkedJoin(outPath, pub, addr)
			if !resume || !ours {
				return "", 0, &epFail{refused: true, code: "file_exists", detail: fmt.Sprintf("%s already exists", echo.Path(outPath))}
			}
			written = enroll.IssuedLater(iat, cutoff)
			replace = !written
		}
		if resume {
			ok, restore := epMarkerMatches(outPath, pub, addr)
			if old != pub || !ok {
				return "", 0, &epFail{refused: true, code: "key_unchanged", detail: "the public key is already this endpoint's key, so nothing would be rotated; make a new key with: mash key create --out NAME.seed"}
			}
			rotating = false
			*r.restored = restore
		} else {
			rotating = old != pub
			*r.restored = !rotating
		}
	}
	if written {
		// The earlier run did everything but remove the pending file: nothing is signed or recorded.
		os.Remove(pending)
		return pub, 0, nil
	}
	revokeAt := epRevokeNow() // one reading: the future-issued check and the revocation use the same time
	if rotating {
		// The old key's issue record must not be dated after the revocation time, or the revocation would not cover
		// that credential. Refused here, nothing has been changed.
		if err := ctl.CheckNotFutureIssued(r.ctx, r.adm, []ctl.RevokeTarget{{Name: addr.String(), Key: old}}, revokeAt, r.stderr); err != nil {
			return "", 0, &epFail{refused: true, code: "future_issued", detail: err.Error()}
		}
	}
	// Another change to the account may have undone the cancellation of an earlier key of this address: those are
	// cancelled with the old one. They are listed here, before the name lock is taken, and what the servers say about
	// them is known here too, because a read takes seconds and the lock is short. After readToSign nothing is read
	// again: two reads and the revocation do not fit in the command's time, and the run could stop with the old key
	// cancelled. So a key that readToSign did not read, which another command has made an earlier one since, refuses the
	// reissue before anything is written, and when readToSign could not list the keys none is checked. A record that
	// cannot be read (of any endpoint) must not block a reissue. A future-dated one of these keys is refused here, before
	// anything is written; the revoke hook checks again.
	var lost []string
	if rotating {
		var keys map[string]time.Time
		var damaged []error
		err := r.listErr
		if err == nil {
			keys, damaged, err = epEarlierKeys(r.ctx, r.adm, addr, nil, old, pub, epStagedPub(pending))
		}
		if err != nil {
			fmt.Fprintf(r.stderr, "warning: earlier keys of %s were not checked: %s\n", addr, config.Clean(plainMsg(err.Error())))
		} else {
			if r.read != nil {
				for k := range keys {
					if _, ok := r.read[k]; !ok {
						return "", 0, &epFail{refused: true, code: "keys_changed", again: true,
							detail: "another command changed the keys of this endpoint meanwhile; nothing was changed"}
					}
				}
			}
			warnDamaged(r.stderr, addr, damaged)
			if lost, err = stillAccepted(r.ctx, r.cfg, r.env, r.servers, keys, r.read); err != nil {
				return "", 0, &epFail{code: "server", detail: admin.RewordUnavailable(err.Error()) + "; nothing was changed", again: true}
			}
			targets := make([]ctl.RevokeTarget, len(lost))
			for i, k := range lost {
				targets[i] = ctl.RevokeTarget{Name: addr.String(), Key: k}
			}
			if err := ctl.CheckNotFutureIssued(r.ctx, r.adm, targets, revokeAt, r.stderr); err != nil {
				return "", 0, &epFail{refused: true, code: "future_issued", detail: err.Error()}
			}
		}
	}
	// The generation of the policy in force is read once, before anything is written: no marker, no staged key.
	if f := r.policyStop(); f != nil {
		return "", 0, f
	}
	// The issue record of the new key is written before the revocation asks for the key directory lock: a policy apply
	// that holds it refuses the reissue here, before anything is written.
	if rotating {
		unlock, err := r.keys.Lock(epKeyLockWait)
		if errors.Is(err, ctlkeys.ErrApplyRunning) {
			return "", 0, epApplyRunning()
		}
		if err == nil {
			unlock() // the revocation takes it again, and reports any other trouble with it
		}
	}
	marker := outPath + ".pending"
	if !makeKey && !resume {
		// The rotation is recorded before the directory moves, and removed only after the JWT is written: a run stopped
		// in between is finished by the same command, which finds the marker.
		os.Remove(marker)
		if err := epWriteNew(marker, epMarker(pub, addr, *r.restored)); err != nil {
			return "", 0, &epFail{code: "write", detail: fmt.Sprintf("cannot record the rotation in %s: %v; nothing was changed", marker, err)}
		}
	}
	madePending := false // this call staged the key
	if makeKey {
		var err error
		if pub, seed, madePending, err = epStageKey(pending); err != nil {
			return "", 0, &epFail{code: "write", detail: fmt.Sprintf("cannot stage the new key in %s: %v; nothing was changed", pending, err)}
		}
		defer clear(seed)
		if epAfterStage != nil {
			epAfterStage()
		}
	}
	// gen is 0 here. Under the policy lock, as a create with no policy issues, so that the first apply neither commits
	// during the issue nor pushes without it (#2530).
	release, herr := policyHoldNone(r.ctx, r.cfg, r.env, r.adm)
	if herr != nil {
		if madePending {
			os.Remove(pending)
		} else if !makeKey && !resume {
			os.Remove(marker)
		}
		var pend *policyPendingError
		if errors.As(herr, &pend) {
			return "", 0, &epFail{code: "policy", wrap: true, detail: "not reissued: " + pend.Error() + "; nothing was changed", hint: "mashctl policy apply --finish"}
		}
		if errors.Is(herr, errPolicyAppeared) {
			return "", 0, &epFail{code: "policy", wrap: true, again: true, detail: "not reissued: " + herr.Error()}
		}
		return "", 0, &epFail{code: "server", wrap: true, detail: "cannot read the policy in force: " + admin.RewordUnavailable(config.Clean(herr.Error())) + "; nothing was changed"}
	}
	defer release()
	// Again under the policy lock: an apply may have taken the key directory lock since the check above, and no new one
	// can while this lock is held. Refused here, before the issue record is written.
	if rotating {
		unlock, err := r.keys.Lock(0)
		if errors.Is(err, ctlkeys.ErrApplyRunning) {
			if madePending {
				os.Remove(pending)
			} else if !makeKey && !resume {
				os.Remove(marker)
			}
			return "", 0, epApplyRunning()
		}
		if err == nil {
			unlock()
		}
	}
	acked := 0
	deps := enroll.Deps{Keys: r.keys, Admin: r.adm, Account: r.acct, IssuedAfter: cutoff, Generation: func(context.Context) (int, error) { return 0, nil }, // none in force: see policyStop
		Revoke: func(ctx context.Context, u string) error {
			if epBeforeRevokeCheck != nil {
				epBeforeRevokeCheck()
			}
			// Another run may have changed the current key since the earlier keys were read.
			again := epWithout(lost, u, pub, epStagedPub(pending))
			users := append([]string{u}, again...)
			// Under the name's lock, for exactly the keys about to be revoked: another reissue may have changed the key
			// since the early look, so this is the check that counts. A refusal revokes nothing.
			targets := make([]ctl.RevokeTarget, len(users))
			for i, k := range users {
				targets[i] = ctl.RevokeTarget{Name: addr.String(), Key: k}
			}
			if err := ctl.CheckNotFutureIssued(ctx, r.adm, targets, revokeAt, r.stderr); err != nil {
				return &epFutureIssuedError{err}
			}
			var out proofBuffer
			n, err := revokeUsers(ctx, r.cfg, r.env, r.servers, users, &out, func() time.Time { return revokeAt })
			printWarnings(out.String(), r.stderr)
			acked = n
			*r.proof = out.proof
			if err != nil {
				return err
			}
			for _, k := range again { // enroll records the current key itself
				ctl.MarkRevoked(ctx, r.adm, k, revokeAt, r.stderr)
			}
			*r.cancelled = len(again)
			return nil
		}}
	res, err := enrollReissue(r.ctx, deps, addr, pub)
	if err != nil {
		var fi *epFutureIssuedError
		if errors.As(err, &fi) {
			if makeKey {
				os.Remove(pending) // a refusal changed nothing: the staged key is not needed
			} else if !resume {
				os.Remove(marker)
			}
			return "", 0, &epFail{refused: true, code: "future_issued", detail: fi.err.Error()}
		}
		if f := epNoRoomFail(err, pub, pending, makeKey); f != nil {
			// Refused before the directory or the account was written. The staged key stays: it may be the only copy of the
			// live key's seed.
			if !makeKey && !resume {
				os.Remove(marker)
			}
			return "", 0, f
		}
		if ref, ok := epRefusalOf(err); ok {
			if ref.Code == enroll.CodeClockBehind {
				// The staged key may be the only copy of the live key's seed, and a resumed run needs its marker: both stay.
				// The marker of a rotation that did not start is removed.
				if !makeKey && !resume && rotating {
					os.Remove(marker)
				}
				return "", 0, &epFail{refused: true, code: ref.Code, detail: ref.Detail, wrap: true, hint: r.again}
			}
			if makeKey {
				os.Remove(pending) // a refusal changed nothing: the staged key is not needed
			} else if !resume {
				os.Remove(marker)
			}
			return "", 0, &epFail{refused: true, code: ref.Code, detail: ref.Detail}
		}
		if errors.Is(err, ctlkeys.ErrApplyRunning) { // an apply that started after the check above: nothing was revoked
			if madePending {
				os.Remove(pending)
			} else if !makeKey && !resume {
				os.Remove(marker)
			}
			return "", 0, epApplyRunning()
		}
		return "", 0, &epFail{code: "server", detail: admin.RewordUnavailable(err.Error()) + "; the endpoint may be partly reissued", again: true}
	}
	var werr error
	switch {
	case makeKey && r.join:
		werr = epPublishStagedJoin(r.base, addr, res.JWT, seed, outPath, pending, replace, false)
	case makeKey:
		werr = epPublishStaged(res.JWT, seed, outPath, pending, true, false)
	default:
		if epAfterEnroll != nil {
			epAfterEnroll()
		}
		if j := r.base.withJWT(addr.String(), res.JWT); replace {
			werr = epReplaceJoin(j, outPath, marker)
		} else {
			werr = writeJoinFile(outPath, j)
		}
		if werr == nil {
			os.Remove(marker)
		}
	}
	if errors.Is(werr, fs.ErrExist) {
		return "", 0, &epFail{refused: true, code: "file_exists", detail: fmt.Sprintf("%s appeared while the command ran; endpoint %s was reissued but %s was not written", outPath, addr, outPath), again: true}
	}
	if werr != nil {
		joinHint := ""
		if r.join {
			joinHint = fmt.Sprintf("remove %s or choose another --out", outPath)
		}
		kept := ""
		if makeKey {
			kept = fmt.Sprintf("; the new key is kept in %s", pending)
		}
		return "", 0, &epFail{code: "write", detail: fmt.Sprintf("endpoint %s was reissued but %s was not written (%v)%s", addr, outPath, werr, kept), again: true, hint: joinHint}
	}
	// enroll.Reissue released the server's name lock before the file was written, and the lock above is local to this
	// host: a run on another host may have changed the key since. Read the record again and compare.
	if epBeforeVerify != nil {
		epBeforeVerify()
	}
	var cur string
	var verr error
	if epVerifyFail != nil {
		verr = epVerifyFail()
	}
	if verr == nil {
		cur, _, verr = r.adm.UserOf(r.ctx, addr)
	}
	if verr != nil {
		kept := ""
		if makeKey {
			kept = fmt.Sprintf(" The staged key %s was kept; the new key is not revoked.", pending)
		}
		return "", 0, &epFail{code: "server", detail: fmt.Sprintf("endpoint %s was reissued and %s was written, but the result could not be confirmed (%s) and the file was kept: run mashctl endpoint show %s and compare its key with the one in the file.%s", addr, outPath, admin.RewordUnavailable(verr.Error()), addr, kept), again: true}
	}
	if cur != res.PublicKey {
		os.Remove(outPath)
		os.Remove(marker)
		if makeKey {
			os.Remove(pending)
		}
		return "", 0, &epFail{code: "superseded", detail: fmt.Sprintf("another reissue changed %s's key while this one ran, so the credentials this run wrote are for a key that is no longer the endpoint's; they were removed", addr), again: true}
	}
	if makeKey {
		// The readback confirmed the key: the staged seed is not needed any more. Removed only now, so a run stopped
		// before this point finds the staged key and finishes without revoking the key it installed.
		os.Remove(pending)
	}
	return res.PublicKey, acked, nil
}

// epAfterStage and epAfterEnroll are test seams: after the key is staged, and after the directory is written and
// before the creds file is. A hook that panics stops the run at that point, as a kill would. epBeforeVerify runs
// right before the directory record is read again to confirm the key.
var (
	epAfterStage   func()
	epAfterEnroll  func()
	epBeforeVerify func()
	// epVerifyFail, when set, returns the error the readback of the directory record fails with.
	epVerifyFail func() error
)

// epStageKey returns the key a --make-key run uses, kept in the pending file at path so a run killed at any later
// point finds the same key when it runs again. An existing pending file is read and its key reused; otherwise a new
// key is made and written (mode 0600, never over an existing file). made is true when this call wrote the file.
func epStageKey(path string) (pub string, seed []byte, made bool, err error) {
	for try := 0; try < 2; try++ {
		fi, lerr := os.Lstat(path)
		switch {
		case lerr == nil:
			if !fi.Mode().IsRegular() {
				return "", nil, false, fmt.Errorf("%s is not a regular file; remove it", path)
			}
			if !epOwnedByCaller(fi) {
				return "", nil, false, fmt.Errorf("%s is owned by another user; remove it and run the command again", path)
			}
			if fi.Mode().Perm()&0o077 != 0 {
				// A staged seed that others can read is not a secret: never revoke a working key for it.
				return "", nil, false, fmt.Errorf("%s has mode %04o and exposes the seed; remove it and run the command again", path, fi.Mode().Perm())
			}
			b, rerr := ctlkeys.ReadOwnedFile(path, "staged seed")
			if rerr != nil {
				return "", nil, false, rerr
			}
			seed = bytes.TrimSpace(b)
			kp, kerr := nkeys.FromSeed(seed)
			if kerr != nil {
				return "", nil, false, fmt.Errorf("%s does not hold a seed; remove it", path)
			}
			defer kp.Wipe()
			pub, err = kp.PublicKey()
			return pub, seed, false, err
		case !errors.Is(lerr, fs.ErrNotExist):
			return "", nil, false, lerr
		}
		kp, kerr := nkeys.CreateUser()
		if kerr != nil {
			return "", nil, false, kerr
		}
		sd, _ := kp.Seed()
		s := append([]byte(nil), sd...) // Wipe clears the key's own copy
		pub, _ = kp.PublicKey()
		kp.Wipe()
		werr := epWriteNew(path, s)
		if werr == nil {
			return pub, s, true, nil
		}
		clear(s)
		if !errors.Is(werr, fs.ErrExist) {
			return "", nil, false, werr
		}
	}
	return "", nil, false, fmt.Errorf("%s keeps appearing; remove it and run again", path)
}

// epPublishStaged writes the creds file for jwtText and seed and then, with removePending, removes the pending file.
// With replace the file at path is replaced, else it is never overwritten.
func epPublishStaged(jwtText string, seed []byte, path, pending string, replace, removePending bool) error {
	if epAfterEnroll != nil {
		epAfterEnroll()
	}
	creds, err := jwt.FormatUserConfig(jwtText, seed)
	if err != nil {
		return errors.New("the creds could not be formatted")
	}
	defer clear(creds)
	if replace {
		err = epReplaceCreds(path, creds)
	} else {
		err = epWriteCredsNew(path, creds)
	}
	if err != nil {
		return err
	}
	// The new creds must be durable before the staged seed goes: a crash after the removal must not leave the old file
	// with the seed gone. A failed sync keeps the pending file.
	if err := epSyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("the creds file %s was written but the directory could not be synced (%w); the staged key %s was kept", path, err, pending)
	}
	if removePending {
		os.Remove(pending)
	}
	return nil
}

// epSyncDir syncs a directory; a test replaces it to record the order against the removal of the staged seed.
var epSyncDir = syncDir

// policyStop refuses a reissue that the policy does not allow: one while the first apply is pending, one that cannot
// read the policy, and any under a policy (it would sign with the scoped key and revoke the old user key: not built yet,
// REQ-010, a later change).
func (r epRun) policyStop() *epFail {
	gen, gerr := policyGenerationInForce(r.ctx, r.cfg, r.env, r.adm)
	var pend *policyPendingError
	if errors.As(gerr, &pend) {
		return &epFail{code: "policy", detail: pend.Error(), hint: "mashctl policy apply --finish"}
	}
	if errors.Is(gerr, errPolicyBucketUnset) {
		return &epFail{code: "server", wrap: true, detail: gerr.Error()}
	}
	if gerr != nil {
		return &epFail{code: "server", wrap: true, detail: "cannot read the policy in force: " + admin.RewordUnavailable(config.Clean(gerr.Error())) + "; nothing was changed"}
	}
	if gen > 0 {
		return &epFail{code: "policy", detail: "reissue under a policy is not built yet"}
	}
	return nil
}
