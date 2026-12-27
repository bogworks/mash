package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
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
  Mail this endpoint sent that is not read yet will be refused.
  Let the receivers read it first.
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

// epLockPath is the lock of the creds file of addr, which renew takes too; with no config directory it is the file
// beside the output.
func epLockPath(cfg config.Config, addr sap.Address, outPath string) string {
	if cp, err := credsFileFor(cfg, addr); err == nil {
		return cp + ".lock"
	}
	return outPath + ".lock"
}

// epOutLockPath is the lock of the output at outPath: a file in the locks folder of the config directory, named by a
// hash of the output's absolute path with the symlinks of its folder resolved, so that no file is made beside the
// output and two spellings of one path share a lock. With no config directory it is <outPath>.lock.
func epOutLockPath(cfg config.Config, outPath string) string {
	if cfg.Dir == "" {
		return outPath + ".lock"
	}
	dir, base := filepath.Split(outPath)
	if !filepath.IsAbs(dir) {
		if wd, err := os.Getwd(); err == nil {
			dir = wd + string(filepath.Separator) + dir // not Join: ".." after a symlink is resolved, not cut
		}
	}
	sum := sha256.Sum256([]byte(filepath.Join(epRealDir(dir), base)))
	return filepath.Join(cfg.Dir, "locks", hex.EncodeToString(sum[:])+".lock")
}

// epRealDir is dir with its symlinks resolved. The part of it that does not exist yet is kept as written.
func epRealDir(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	parent, name := filepath.Split(strings.TrimRight(dir, string(filepath.Separator)))
	if parent == "" || parent == dir {
		return filepath.Clean(dir)
	}
	return filepath.Join(epRealDir(parent), name)
}

// epLockOutputs takes the locks of a run that writes outPath for addr: the lock of the creds file of the address, then
// the lock of the output. create and reissue take both, so two of their runs on one file meet on one lock. renew takes
// only the creds lock of its own endpoint, so a run whose --out is another endpoint's own creds file does not meet that
// endpoint's renew. One file is locked once: two locks of one file block each other. Nothing is written into a lock
// file. The order is these two, then the name and key locks.
func epLockOutputs(cfg config.Config, addr sap.Address, outPath string) (unlock func(), err error) {
	var held []func()
	unlock = func() {
		for _, u := range slices.Backward(held) {
			u()
		}
	}
	var first os.FileInfo
	for _, p := range []string{epLockPath(cfg, addr, outPath), epOutLockPath(cfg, outPath)} {
		if fi, err := os.Stat(p); err == nil && first != nil && os.SameFile(first, fi) {
			continue
		}
		var u func()
		lerr := epPrepDir(filepath.Dir(p))
		if lerr == nil {
			u, lerr = ctlkeys.LockFile(p, epLockWait)
		}
		if lerr != nil {
			unlock()
			switch {
			case errors.Is(lerr, syscall.EISDIR):
				return nil, epOldLockFail(p)
			case errors.Is(lerr, ctlkeys.ErrLockBusy):
				return nil, pathFail("another run is writing %s; run this again later", "another run is writing this file; run this again later:", outPath)
			}
			return nil, cliframe.Failf("cannot take the lock %s: %s; nothing was changed", p, strings.TrimPrefix(lerr.Error(), "mashctl: ")).WithWrap()
		}
		held = append(held, u)
		first, _ = os.Stat(p)
	}
	return unlock, nil
}

// epOldLockFail is the refusal of create and reissue for the directory lock of an earlier mash at lockPath.
func epOldLockFail(lockPath string) error {
	return pathFail("another run is writing, or an older mash left the directory %s; if no run is going, remove it once",
		"another run is writing, or an older mash left a lock directory; if no run is going, remove it once:", lockPath)
}

// epStagedRevoked is the refusal for the staged key at pending that was revoked. The file is kept, and the hint moves it
// aside and runs the same command (again). again is "" for a deleted address, which no run can use again.
func epStagedRevoked(pending, again string) error {
	if again == "" {
		return pathFail("the staged key %s was revoked and the address was deleted and cannot be used again; the file was kept: move it aside",
			"the address was deleted and cannot be used again; the revoked staged key was kept, move it aside:", pending).WithHint(epAsideHint(pending, ""))
	}
	return pathFail("the staged key %s was revoked; it was kept: move it aside and run again",
		"the staged key was revoked; it was kept: move it aside and run again:", pending).WithHint(epAsideHint(pending, again))
}

// epOthersFile reports whether <out>.pending is there and is not the marker of a rotation of addr to pub.
func epOthersFile(outPath string, addr sap.Address, pub string) bool {
	if _, err := os.Lstat(outPath + ".pending"); err != nil {
		return false
	}
	ok, _ := epMarkerMatches(outPath, pub, addr)
	return !ok
}

// epOthersPending is the refusal of a create or reissue with --public-key beside a <out>.pending that is not the marker
// of this rotation, or nil. A staged key is finished by a reissue that makes its own key (reissueOut), with a file at the
// output path moved aside first. A marker holds no secret, and only the public key file of its run finishes it: it is
// moved aside, and the same command (again) runs.
// join reports whether reissueOut names --out. keyOf is the directory's user key of an address: with no endpoint a
// staged key is moved aside, and a marker whose key the directory names is left for its reissue, which is the hint.
func epOthersPending(outPath string, addr sap.Address, pub, again, reissueOut string, join bool, keyOf func(sap.Address) (string, error)) error {
	if !epOthersFile(outPath, addr, pub) {
		return nil
	}
	pending := outPath + ".pending"
	refusal := func(hint string) error {
		return pathFail("%s is another run's staged key or marker; it was kept and nothing was changed",
			"another run's staged file: it was kept and nothing was changed", pending).WithHint(hint)
	}
	unread := func(err error) error {
		return cliframe.Failf("%s; nothing was changed", admin.RewordUnavailable(err.Error())).WithWrap().WithHint(again)
	}
	aside := epAsideHint(pending, again)
	if staged := epStagedPub(pending); staged != "" {
		switch key, err := keyOf(addr); {
		case err != nil:
			return unread(err)
		case key == "":
			return refusal(aside)
		}
		if _, err := os.Lstat(outPath); err == nil && !epOutHolds(outPath, addr, true, staged) {
			return refusal(epAsideHint(outPath, reissueOut))
		}
		return refusal(reissueOut)
	}
	mpub, maddr, ok := epReadMarker(pending)
	if !ok {
		return refusal(aside)
	}
	key, err := keyOf(maddr)
	switch {
	case err != nil:
		return unread(err)
	case key != mpub:
		return refusal(aside)
	}
	// reissueOut names addr once; the public key file's name is not known.
	finish := strings.Replace(reissueOut, " "+addr.String(), " "+maddr.String(), 1)
	// The marker is beside the creds file, so the command has no --out, and --public-key needs one.
	if !join {
		finish += " " + flagWord("--out", outPath, "PATH")
	}
	finish += " --public-key PATH"
	if _, err := os.Lstat(outPath); err == nil {
		if _, _, ours := epMarkedJoin(outPath, mpub, maddr); !ours {
			finish = epAsideHint(outPath, finish)
		}
	}
	return pathFail("%s is the file of a stopped reissue, which that reissue finishes; nothing was changed",
		"a stopped reissue's file, that reissue finishes it; nothing was changed:", pending).WithHint(finish)
}

// epReadMarker is the public key and the address the rotation marker at pending names; ok is false for any other file.
func epReadMarker(pending string) (pub string, addr sap.Address, ok bool) {
	if fi, err := os.Lstat(pending); err != nil || !fi.Mode().IsRegular() {
		return "", addr, false
	}
	b, err := os.ReadFile(pending)
	if err != nil {
		return "", addr, false
	}
	defer clear(b)
	lines := strings.Split(string(b), "\n")
	if len(lines) < 3 || !nkeys.IsValidPublicUserKey(lines[0]) {
		return "", addr, false
	}
	if addr, err = sap.ParseAddress(lines[1]); err != nil {
		return "", addr, false
	}
	rest, named := bytes.CutPrefix(b, epMarker(lines[0], addr, false))
	if !named || !epRestoreLine.Match(rest) {
		return "", addr, false
	}
	return lines[0], addr, true
}

// errEpUnverified is epRemovePending's error when the output, read back, does not hold the key.
var errEpUnverified = errors.New("the output does not hold the key")

// epPendingLeft is the failure of a create or reissue (done says which) that wrote the output and kept <out>.pending:
// the output, read back, does not hold the key, and the same command (again) finishes; or the file could not be
// removed. It is no success: the next reissue would finish with the key left there instead of making a new one. bak is
// where the file that was at the output path went, if one was moved.
func epPendingLeft(addr sap.Address, done, outPath, bak, again string, err error) error {
	pending := outPath + ".pending"
	if errors.Is(err, errEpUnverified) {
		if _, lerr := os.Lstat(pending); errors.Is(lerr, fs.ErrNotExist) {
			return cliframe.Failf("endpoint %s was %s, but %s, read back, does not hold its key%s",
				addr, done, outPath, oldFileNote(bak)).WithWrap().WithHint(again)
		} else if lerr != nil {
			var pe *fs.PathError
			if errors.As(lerr, &pe) {
				lerr = pe.Err // the path is named already
			}
			return cliframe.Failf("endpoint %s was %s, but %s, read back, does not hold its key, and %s cannot be looked at: %v%s",
				addr, done, outPath, pending, lerr, oldFileNote(bak)).WithWrap().WithHint(again)
		}
		return cliframe.Failf("endpoint %s was %s, but %s, read back, does not hold its key, so %s was kept%s",
			addr, done, outPath, pending, oldFileNote(bak)).WithWrap().WithHint(again)
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err // the path is named already
	}
	return cliframe.Failf("endpoint %s was %s and %s was written, but %s could not be removed: %v%s",
		addr, done, outPath, pending, err, oldFileNote(bak)).WithWrap().WithHint(epAsideHint(pending, ""))
}

// epAtRemove is a test seam called right before epRemovePending removes the file (removed false) and right after.
var epAtRemove func(removed bool)

// epRemovePending removes <outPath>.pending, the staged seed or rotation marker, and only while the file holds the key
// pub for addr. It is the only removal of that file, and nothing renames over it. Call it under the output's lock. drop is
// true when nothing is left to finish with the file (ADR 0297): a refused run removes the .pending file it made, and a
// superseded run, whose key is dead, the file of its key. Else the run made or resumes the file, and it goes once the
// output, read back, holds the key; with ownSeed, for a key made here, the key's seed too, since the .pending file may
// be the only other copy of it. Without drop the output is read whether or not there is such a file, and the error is
// errEpUnverified when it does not hold the key. Every other run keeps the file. Else the
// error is that of the removal: a run that succeeded reports either (epPendingLeft), and a refused one names the file
// that is still there (epNoteKept).
func epRemovePending(outPath string, addr sap.Address, join bool, pub string, ownSeed, drop bool) error {
	pending := outPath + ".pending"
	// Asked first: a run that made no .pending file is no success either when its output does not hold the key.
	if !drop {
		if ownSeed { // epOutUser reads creds alone: a user JWT without its seed does not count
			if have, _, err := epOutUser(outPath, addr, join); err != nil || have != pub {
				return errEpUnverified
			}
		} else if !epOutHolds(outPath, addr, join, pub) {
			return errEpUnverified
		}
	}
	if marker, _ := epMarkerMatches(outPath, pub, addr); !marker && epStagedPub(pending) != pub {
		return nil
	}
	if epAtRemove != nil {
		epAtRemove(false)
	}
	err := os.Remove(pending)
	if epAtRemove != nil {
		epAtRemove(true)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// epOutHolds reports whether the file at path holds a credential of the key pub for addr: the creds file, or with join
// the creds or the user JWT in the join file.
func epOutHolds(path string, addr sap.Address, join bool, pub string) bool {
	if have, _, err := epOutUser(path, addr, join); err == nil {
		return have == pub
	}
	if !join {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	defer clear(raw)
	var j joinFile
	if json.Unmarshal(raw, &j) != nil {
		return false
	}
	uc, err := jwt.DecodeUserClaims(j.UserJWT)
	return err == nil && uc.Subject == pub && uc.Name == addr.String()
}

// runEndpointReissue is `mashctl endpoint reissue`.
func runEndpointReissue(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	if helpAsked(args) {
		fmt.Fprint(stdout, endpointReissueUsage)
		return 0
	}
	in, err := parseEpInput(endpointReissueSpec, args, g)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonRequested(args))
	}
	t, res, err := epReissue(&in, g, env, lookup, stderr)
	if err != nil {
		var bare *epBare
		if errors.As(err, &bare) {
			err = epNoteKept(err, t.outPath+".pending")
			return epReport(stdout, stderr, err, in.json)
		}
		err = headlined(err, t.outPath, in.values["--public-key"])
		if t.outPath != "" {
			err = epNoteKept(err, t.outPath+".pending")
		}
		return cliframe.ReportFold(stdout, stderr, err, in.json)
	}
	epPrint(stdout, "reissue", t, res, g.Detail, in.json)
	return 0
}

// epReissue gives the endpoint new credentials, or with --dry-run checks that it could.
func epReissue(in *epInput, g cliframe.Global, env func(string) string, lookup config.Lookup, stderr io.Writer) (epTarget, epResult, error) {
	addr, dry := in.addr, in.flags["--dry-run"]
	t, err := epLoadTarget("reissue", in, g, env, lookup)
	if err != nil {
		return t, epResult{}, err
	}
	cfg, outPath, pub := t.cfg, t.outPath, t.pub
	servers := serverCount(cfg)
	// A refusal that leaves <out>.pending behind says how to finish or clear it.
	refuse := func(r *epRefusal) (epTarget, epResult, error) {
		e := epErrOf(addr, r.Code, r.Detail)
		if hint := epKeptHint(t, r.Code, ""); hint != "" {
			e = e.WithHint(hint)
		}
		if gone, ok := t.goneKey(r.Code, e); ok {
			return t, epResult{}, gone
		}
		return t, epResult{}, e
	}
	// Whether a file is at the output path is noted here, before the lock: one that appears since is left alone.
	_, atOut := os.Lstat(outPath)
	outExisted := atOut == nil
	if t.join {
		// Beside <out>.pending a join file is never written over a file. The exceptions are the files of a killed run
		// (look): with a key made here its key is staged, and with a supplied key the rotation marker vouches for the
		// join file. With no pending file the file there is backed up, unless epOutFree refuses it.
		outFree := epOutFree
		if _, perr := os.Lstat(outPath + ".pending"); perr == nil {
			outFree = nil
			if !t.makeKey {
				if _, _, ours := epMarkedJoin(outPath, pub, addr); !ours {
					outFree = epPathFree
				}
			}
		}
		if outFree != nil {
			if ref := outFree(outPath); ref != nil {
				return refuse(ref)
			}
		}
	}
	keys, acct, err := epAccountOf(cfg, env)
	if err != nil {
		return refuse(&epRefusal{"no_account_key", err.Error()})
	}
	announceTarget(cfg, env, stderr, in.detail)
	adm, ctx, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg, env)
	if err != nil {
		if f := serverAddrNote(err, unchangedNote(dry)); f != nil {
			return t, epResult{}, f
		}
		if fail := serverFailNote(err, "; nothing was changed"); fail != nil {
			return t, epResult{}, fail
		}
		return t, epResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; nothing was changed")
	}
	defer closeAdmin()

	proof := &revokeProof{}
	restored, cancelled := new(bool), new(int)
	limit := &stepLimit{cfg: cfg, cur: ctx}
	defer limit.close()
	run := epRun{limit: limit, proof: proof, restored: restored, cancelled: cancelled, ctx: ctx, adm: adm, cfg: cfg, env: env, servers: servers, keys: keys, acct: acct, stderr: stderr,
		base: t.base, join: t.join, outExisted: outExisted, again: t.again,
		reissueCmd: t.reissue, reissueOut: t.reissueOut, deleted: t.deleted, createSame: t.createSame, show: in.cmd("mashctl endpoint show", addr.String())}
	failed := func(f *epFail) (epTarget, epResult, error) {
		if f.bare != nil {
			return t, epResult{}, f.bare
		}
		e := f.err(addr)
		if gone, ok := t.goneKey(f.code, e); ok {
			return t, epResult{}, gone
		}
		if f.hint == "" && !f.again || f.code == "creds_mismatch" || f.code == "creds_unreadable" {
			if hint := epKeptHint(t, f.code, ""); hint != "" {
				e = e.WithHint(hint)
			}
		}
		if !f.noHint || f.noRoom { // else no command helps, with another key either
			e = epMovedMarker(t, f.code, f.hint, e)
		}
		if f.code == "endpoint_missing" {
			e = e.WithHint(in.cmd("mashctl endpoint list"))
		}
		if hint, slow := run.limit.hint(t.again); slow && !f.refused || f.again && f.hint == "" {
			e = e.WithHint(hint)
		}
		return t, epResult{}, e
	}
	if f := run.preflight(addr); f != nil {
		return failed(f)
	}

	// Under a policy the operator key writes the account, and the reads of the account below need it: the stop comes
	// first, so that nothing is read or changed without the key. A dry run needs no key (ADR 0249): it makes the checks
	// that do without, and says what it did not check. A key that is there and cannot be read stops both.
	if gen, gerr := policyGenerationInForce(ctx, cfg, env, adm); gerr == nil && gen > 0 {
		if err := policyReissueStop(cfg, env, keys); err != nil {
			if _, _, kerr := keys.Operator(); !dry || !errors.Is(kerr, ctlkeys.ErrNoOperatorKey) {
				return t, epResult{}, err
			}
			run.noKey = true
		}
	}

	resume := false      // --public-key names the directory's key and a matching rotation marker is there
	var cutoff time.Time // of the supplied key (epRevokedFor)
	if !t.makeKey {
		// The supplied key is never signed (or re-signed, in the resume and restore cases of epKeyUnchanged, where it
		// is the directory's current key) while the account JWT revokes it. A refusal here leaves any marker as it is.
		if !run.noKey {
			rev, rerr := run.readToSign(addr, pub)
			after, f := epKeyRevokedFail(ctx, adm, addr, pub, rev, rerr, t.reissue)
			if f != nil && !f.noRoom {
				return failed(f)
			}
			cutoff, run.full = after, f
		}
		ref, res, err := epKeyUnchanged(ctx, adm, addr, pub, outPath)
		if err != nil {
			return t, epResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
		} else if ref != nil {
			return refuse(ref)
		}
		resume = res
	}
	if !run.noKey {
		if err := checkServerSet(ctx, cfg, env, servers); err != nil {
			if f := serverFailNote(err, "; nothing was changed"); f != nil {
				return t, epResult{}, f
			}
			return t, epResult{}, cliframe.Failf("%v", err).WithHint("mashctl doctor")
		}
	}
	if serr := epSigningCheck(keys); serr != nil {
		return t, epResult{}, serr
	}
	if dry {
		again, f := run.plan(addr, t.makeKey, pub, outPath, resume, cutoff)
		if f != nil {
			return failed(f)
		}
		if run.noKey {
			fmt.Fprintln(stderr, cliframe.Fold("warning: the servers and the keys of "+addr.String()+" were not checked: under a policy that needs the operator key"))
		}
		// The line about unread mail is for a key that changes: not for one the directory already names, unless a
		// stopped rotation to it is being finished.
		rotated := true
		if !t.makeKey {
			if cur, _, err := adm.UserOf(ctx, addr); err == nil && cur == pub {
				ok, restore := epMarkerMatches(outPath, pub, addr)
				rotated = ok && !restore
			}
		}
		return t, epResult{planned: true, rotated: rotated, cancelledAgain: again}, nil
	}

	userPub, acked, pol, f := run.reissue(addr, t.makeKey, pub, outPath, resume, cutoff)
	if f != nil {
		return failed(f)
	}
	// The old key is cancelled, by this run or by the run it finishes, except where run.restored says none was.
	return t, epResult{userPub: userPub, acked: acked, proof: *proof, rotated: !*restored, cancelledAgain: *cancelled, reissued: pol}, nil
}

// reissuePush revokes users, the old user key of a reissue under a policy and the earlier ones a server accepts again, in
// one write of the account, on every server, at the time at. It calls record as the last step before its push.
type reissuePush = func(ctx context.Context, users []string, at time.Time, record func(context.Context) error) error

// policyReissued is what the account write of a reissue under a policy did.
type policyReissued struct {
	proved, servers int  // the servers proved to apply the account record, and the servers asked
	wrote           bool // a push happened (false: the old key was already revoked, or the rotation needed none)
	proof           revokeProof
	putBack         int // the lost revocations of other keys the writes put back
}

// policyReissuedLine is the success line of a reissue under a policy: the write's server count when a write happened,
// else only that the old key no longer works. It folds at 80 columns.
func policyReissuedLine(name string, pr *policyReissued) string {
	if !pr.wrote {
		return cliframe.Fold(fmt.Sprintf("reissued %s; its old key no longer works", name))
	}
	return cliframe.Fold(fmt.Sprintf("reissued %s on %d of %d servers; its old key no longer works", name, pr.servers, pr.servers))
}

// epMarker is what the rotation marker <out>.pending holds: the public key being rotated to and the address, and for
// the restore case (the directory already named the key) a third line, so that the rerun of a stopped run knows that
// nothing was cancelled. The third line also names the file that was at out (epSawFile); 0.6.6 wrote it without.
func epMarker(pub string, addr sap.Address, restore bool) []byte {
	m := pub + "\n" + addr.String() + "\n"
	if restore {
		m += "restore\n"
	}
	return []byte(m)
}

// epSawFile is what a restore marker says about the file at path: its sha256, or "none" when there is no file.
func epSawFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "none", nil
	}
	if err != nil {
		return "", err
	}
	defer clear(b)
	return fmt.Sprintf("%x", sha256.Sum256(b)), nil
}

// epRestoreLine is what may follow the key and the address in a rotation marker.
var epRestoreLine = regexp.MustCompile(`^(?:(restore)(?: (none|[0-9a-f]{64}))?\n)?$`)

// epMarkerFor reports whether the marker file for outPath names pub and addr, whether it marks a restore, and what it
// says of the file that was at outPath then (epSawFile), "" when it does not say.
func epMarkerFor(outPath, pub string, addr sap.Address) (ok, restore bool, saw string) {
	fi, err := os.Lstat(outPath + ".pending")
	if err != nil || !fi.Mode().IsRegular() {
		return false, false, ""
	}
	b, err := os.ReadFile(outPath + ".pending")
	if err != nil {
		return false, false, ""
	}
	rest, named := bytes.CutPrefix(b, epMarker(pub, addr, false))
	m := epRestoreLine.FindSubmatch(rest)
	if !named || m == nil {
		return false, false, ""
	}
	return true, len(m[1]) > 0, string(m[2])
}

// epMarkerMatches reports whether the marker file for outPath names pub and addr, and whether it marks a restore.
func epMarkerMatches(outPath, pub string, addr sap.Address) (ok, restore bool) {
	ok, restore, _ = epMarkerFor(outPath, pub, addr)
	return ok, restore
}

// epMarkedJoin reports whether the file at outPath is the join file of an earlier run for the supplied key pub: the
// rotation marker names pub and addr, the file is for addr, and it holds a credential of both, issued at iat. sum is
// the sha256 of the file, as a restore marker writes it.
func epMarkedJoin(outPath, pub string, addr sap.Address) (iat int64, sum string, ok bool) {
	if marked, _ := epMarkerMatches(outPath, pub, addr); !marked {
		return 0, "", false
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		return 0, "", false
	}
	j, err := joinfile.Parse(raw)
	if err != nil || j.Address != addr.String() {
		return 0, "", false
	}
	uc, err := jwt.DecodeUserClaims(j.UserJWT)
	if err != nil || uc.Subject != pub || uc.Name != addr.String() {
		return 0, "", false
	}
	return uc.IssuedAt, fmt.Sprintf("%x", sha256.Sum256(raw)), true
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
	if recorded, err := epIssueRecorded(ctx, adm, pub); err != nil || !recorded {
		return nil, false, err // the restore case
	}
	return &epRefusal{"key_unchanged", "the public key is already this endpoint's key, so nothing would be rotated; make a new key with: mash key create --out NAME.seed"}, false, nil
}

// epIssueRecorded reports whether pub has an issue record that holds: one is there, and no issued_at in it is missing
// or malformed. A restore is for a key without one.
func epIssueRecorded(ctx context.Context, adm *admin.Admin, pub string) (bool, error) {
	if _, found, err := adm.IssuedByKey(ctx, pub); err != nil || !found {
		return false, err
	}
	_, _, err := adm.IssuedHistoryByKey(ctx, pub)
	var bad *admin.MalformedIssuedAtError
	var incomplete *admin.IncompleteHistoryError
	switch {
	case errors.As(err, &bad):
		return false, nil
	case err != nil && !errors.As(err, &incomplete):
		return false, err
	}
	return true, nil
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
// earlier run was stopped after the directory moved), so the file still holds the previous key. No file is fine. The
// hint of a refusal moves the file aside and runs the command (again) that was refused.
func epCheckCreds(path string, addr sap.Address, dirUser, dirAcct string, staged bool, again string) *epFail {
	unreadable := func(why string) *epFail {
		return &epFail{refused: true, code: "creds_unreadable", detail: fmt.Sprintf("the creds file %s exists but %s; nothing was changed", path, why), hint: epAsideHint(path, again)}
	}
	raw, err := ctlkeys.ReadOwnedFile(path, "creds file")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &epFail{refused: true, code: "creds_unreadable", detail: fmt.Sprintf("%v; nothing was changed", err), hint: epAsideHint(path, again)}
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
	return &epFail{refused: true, code: "creds_mismatch", detail: fmt.Sprintf("the creds file %s is not this endpoint's current creds: %s; nothing was changed", path, why), hint: epAsideHint(path, again)}
}

// epRun is what one reissue needs: the open admin connection, the keys and the server settings.
type epRun struct {
	reissueCmd, show string                          // the commands a refusal or failure names, with the global flags
	reissueOut       string                          // the reissue that finishes with a staged key (epTarget.reissueOut)
	deleted          func(sap.Address) (bool, error) // epTarget.deleted
	createSame       string                          // epTarget.createSame
	ctx              context.Context
	adm              *admin.Admin
	cfg              config.Config
	env              func(string) string
	servers          int
	keys             *ctlkeys.Authority
	acct             string
	stderr           io.Writer
	base             joinBase     // the servers and CA of a join file
	join             bool         // --out: the output is a join file and nothing is installed here
	outExisted       bool         // a file was at the output path when the command looked, before the lock
	again            string       // the command that finishes a run that did part of its work
	noKey            bool         // a dry run under a policy without the operator key: the account is not read
	full             *epFail      // the supplied key has no room in its issue record: refused only if the run signs
	proof            *revokeProof // set by the revoke hook: the servers the revocation was proved on
	restored         *bool        // set when no key is cancelled: the supplied key was already the endpoint's, or a create was stopped

	cancelled *int // set by the revoke hook: the earlier keys that were cancelled again

	limit *stepLimit // the time of each step

	listed  bool                                // list ran
	earlier map[string]time.Time                // the earlier keys of the address (earlierKeys)
	damaged []error                             // the entries of the issue record that could not be used
	listErr error                               // why the earlier keys could not be listed
	read    map[string]apply.KeyRevocationTimes // what readToSign read, by key
}

// keyOf is epEndpointKey on the run's connection.
func (r *epRun) keyOf(a sap.Address) (string, error) { return epEndpointKey(r.ctx, r.adm, a) }

// epEarlierKeys lists the earlier keys for a reissue (earlierKeys); a test replaces it.
var epEarlierKeys = earlierKeys

// list lists the earlier keys of addr, once in a run.
func (r *epRun) list(addr sap.Address) {
	r.listed = true
	r.earlier, r.damaged, r.listErr = epEarlierKeys(r.ctx, r.adm, addr, nil)
}

// readToSign reads how the account JWT revokes pub, the key to be signed. The same read asks about the earlier keys of
// addr and keeps the answers on the run, so that a reissue reads once. When the earlier keys cannot be listed, pub is
// read alone: reissue then says that they were not checked, and cancels none of them.
func (r *epRun) readToSign(addr sap.Address, pub string) (apply.KeyRevocationTimes, error) {
	r.list(addr)
	earlier := slices.DeleteFunc(slices.Sorted(maps.Keys(r.earlier)), func(k string) bool { return k == pub })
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

// epAfterRecord is a test seam called under a policy between the issue record and the check of the name lock.
var epAfterRecord func()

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

// epLooked is what a reissue found out before it changes anything.
type epLooked struct {
	gen      int       // the generation of the policy in force, 0 with none
	rotating bool      // the directory key will be revoked: false for a resume, which only writes the output
	written  bool      // the join file already holds this key: an earlier run wrote it and was stopped
	iat      int64     // of the credential in that file
	existed  bool      // the file at the join file's path is backed up, then the new one written (ADR 0296, ADR 0304)
	replace  bool      // it holds this key with a credential that a renewal cancelled since: it is written again
	cutoff   time.Time // of the key to sign (epRevokedFor)
	revokeAt time.Time // the time of the revocation
	lost     []string  // the earlier keys that a server still accepts
}

// look is every check of a reissue that comes before its first change, for the real run, which holds the lock of the
// output, and for a dry run. It changes nothing. The arguments are reissue's.
func (r *epRun) look(addr sap.Address, makeKey bool, pub, outPath string, resume bool, cutoff time.Time, dry bool) (epLooked, *epFail) {
	k := epLooked{cutoff: cutoff}
	full := r.full // the refusal of a key with no room in its issue record, kept until it is known whether the run signs
	pending := outPath + ".pending"
	warn := r.stderr
	if dry {
		warn = io.Discard // its warning says that the key is being revoked
	}
	old, dirAcct, uerr := r.adm.UserOf(r.ctx, addr)
	if errors.Is(uerr, admin.ErrNoRecord) {
		return k, &epFail{refused: true, code: "endpoint_missing", detail: ""}
	}
	if uerr != nil {
		return k, &epFail{code: "server", detail: admin.RewordUnavailable(uerr.Error())}
	}
	k.rotating = true
	// A run that held the lock before this one, or another program, may have put a file at the join file's path: look
	// again under the lock, before anything changes. (The creds file in the config folder has epCheckCreds.)
	there := false // a file is at the join file's path
	if r.join {
		_, serr := os.Lstat(outPath)
		_, perr := os.Lstat(pending)
		there = serr == nil
		k.existed = there && r.outExisted && perr != nil
		if perr != nil {
			if ref := epOutFree(outPath); ref != nil {
				return k, &epFail{refused: true, code: ref.Code, detail: ref.Detail}
			}
		}
	}
	if makeKey {
		// The marker of a rotation comes before the files at the output path: the join file there may be the one its
		// reissue finishes.
		if f := r.markerFail(addr, outPath); f != nil {
			return k, f
		}
		// The creds file is checked under the lock, before anything is staged or revoked: a file that is not this
		// endpoint's current creds is never overwritten.
		stagedPub := epStagedPub(pending)
		if stagedPub != "" && !r.noKey {
			// A staged key that the account JWT has revoked can never be used: refuse before anything changes.
			rev, rerr := r.readToSign(addr, stagedPub)
			after, f := r.stagedRevokedFail(r.ctx, addr, stagedPub, pending, rev, rerr)
			if f != nil && !f.noRoom {
				return k, f
			}
			k.cutoff, full = after, f
		}
		staged := stagedPub != "" && stagedPub == old
		if r.join {
			// Nothing is installed here: the join file is the output, and only the staged key of a killed run may
			// have written it already.
			if there {
				have, iat, herr := epOutUser(outPath, addr, true)
				switch {
				case herr == nil && staged && have == stagedPub:
					k.iat, k.written = iat, enroll.IssuedLater(iat, k.cutoff)
					k.replace = !k.written
				case !k.existed:
					return k, appearedFail(outPath)
				}
			}
		} else if f := epCheckCreds(outPath, addr, old, dirAcct, staged, r.again); f != nil {
			return k, f
		}
		k.rotating = !staged
		if staged {
			// An earlier run moved the directory to the staged key. A reissue cancelled the old key first; a stopped
			// create leaves the same files and cancelled nothing. The key's first issue record tells them apart: a later
			// run of either kind, or a renewal, records the same key again.
			rec, found, err := r.adm.FirstIssuedByKey(r.ctx, stagedPub)
			if err != nil {
				return k, &epFail{code: "server", detail: admin.RewordUnavailable(err.Error())}
			}
			*r.restored = !found || rec.Purpose != store.PurposeRotation
		}
	} else {
		// The one file that may be there and stays is the join file an earlier run of this command wrote before it was
		// stopped. Any other is backed up (existed) or was put there since the command looked.
		if there {
			iat, sum, ours := epMarkedJoin(outPath, pub, addr)
			switch {
			case resume && ours:
				// The file a restore found at the path is not the output of its stopped run, so it is backed up and a new one
				// is signed and written (ADR 0307). A marker that does not say which file that was counts it as that one, and
				// so does one that cannot be read this time.
				if ok, restore, saw := epMarkerFor(outPath, pub, addr); !ok || restore && (saw == "" || saw == sum) {
					k.existed = true
					break
				}
				k.iat, k.written = iat, enroll.IssuedLater(iat, k.cutoff)
				k.replace = !k.written
			case !k.existed:
				return k, appearedFail(outPath)
			}
		}
		// Only this rotation's own marker may be at the pending path: anything else is another run's.
		if err := epOthersPending(outPath, addr, pub, r.again, r.reissueOut, r.join, r.keyOf); err != nil {
			return k, &epFail{bare: err}
		}
		if resume {
			ok, restore := epMarkerMatches(outPath, pub, addr)
			if old != pub || !ok {
				return k, &epFail{refused: true, code: "key_unchanged", detail: "the public key is already this endpoint's key, so nothing would be rotated; make a new key with: mash key create --out NAME.seed"}
			}
			k.rotating = false
			*r.restored = restore
		} else {
			k.rotating = old != pub
			*r.restored = !k.rotating
		}
	}
	// The generation of the policy in force is read once, before anything is written: no marker, no staged key.
	var stop *epFail
	if k.gen, stop = r.policyStop(); stop != nil {
		return k, stop
	}
	// Under a policy the operator key writes the account (the old user key is revoked in it) and its absence stops
	// here, before a marker is written or a key is staged.
	if k.gen > 0 && !r.noKey {
		if err := policyReissueStop(r.cfg, r.env, r.keys); err != nil {
			return k, &epFail{bare: err}
		}
	}
	// The key to sign, when it is one there already, needs room for one more entry in its issue record: asked before
	// anything is changed, an earlier key cancelled included. A run that found its join file written signs nothing.
	sign, stagedKey := pub, ""
	if makeKey {
		stagedKey = epStagedPub(pending)
		sign = stagedKey
	}
	if sign != "" && !k.written {
		if full != nil {
			return k, full
		}
		if f := r.noRoom(addr, sign, pending, makeKey); f != nil {
			return k, f
		}
	}
	k.revokeAt = epRevokeNow() // one reading: the future-issued check and the revocation use the same time
	if k.rotating {
		// The old key's issue record must not be dated after the revocation time, or the revocation would not cover
		// that credential. Refused here, nothing has been changed.
		if _, err := ctl.CheckNotFutureIssued(r.ctx, r.adm, []ctl.RevokeTarget{{Name: addr.String(), Key: old}}, k.revokeAt, warn); err != nil {
			return k, &epFail{refused: true, code: "future_issued", detail: err.Error()}
		}
	}
	// Another change to the account may have undone the cancellation of an earlier key of this address: those are
	// cancelled with the old one, or by themselves when there is no old one to cancel (an earlier run did that). They are
	// listed and read once in a run, before the name lock is taken, because a read takes seconds and the lock is short:
	// by readToSign when it ran, else here. One list is enough. A key that another command replaces after it was
	// cancelled by that command, and the key to cancel now is read under the name lock. A record that cannot be read (of
	// any endpoint) must not block a reissue. A future-dated one of these keys is refused here, before anything is
	// written; revoke checks again.
	if r.noKey {
		return k, nil
	}
	if !r.listed {
		r.list(addr)
	}
	if err := r.listErr; err != nil {
		fmt.Fprintf(r.stderr, "warning: earlier keys of %s were not checked: %s\n", addr, config.Clean(plainMsg(err.Error())))
	} else {
		keys := maps.Clone(r.earlier)
		for _, key := range []string{old, pub, epStagedPub(pending)} {
			delete(keys, key)
		}
		warnDamaged(r.stderr, addr, r.damaged)
		var err error
		if k.lost, err = stillAccepted(r.ctx, r.cfg, r.env, r.servers, keys, r.read); err != nil {
			return k, &epFail{code: "server", detail: admin.RewordUnavailable(err.Error()) + "; nothing was changed", again: true}
		}
		targets := make([]ctl.RevokeTarget, len(k.lost))
		for i, key := range k.lost {
			targets[i] = ctl.RevokeTarget{Name: addr.String(), Key: key}
		}
		if _, err := ctl.CheckNotFutureIssued(r.ctx, r.adm, targets, k.revokeAt, warn); err != nil {
			return k, &epFail{refused: true, code: "future_issued", detail: err.Error()}
		}
	}
	return k, nil
}

// stagedRevokedFail is epKeyRevokedFail for the staged key pub in the file pending.
func (r *epRun) stagedRevokedFail(ctx context.Context, addr sap.Address, pub, pending string, rev apply.KeyRevocationTimes, rerr error) (cutoff time.Time, fail *epFail) {
	revoked, cutoff, unsure, err := epRevokedBy(ctx, r.adm, addr, pub, rev, rerr)
	if err != nil {
		return time.Time{}, epStagedUnknown(pending, err)
	}
	if unsure != epSure {
		detail, hint := epStagedUnsure(pending, unsure, r.reissueOut)
		return cutoff, &epFail{refused: true, code: "staged_key_revoked", detail: detail, hint: hint, wrap: unsure.noRoom(), noRoom: unsure.noRoom()}
	}
	if revoked {
		again := r.again
		if deleted, err := r.deleted(addr); err == nil && deleted { // deleted while the run went on
			again = ""
		}
		return time.Time{}, &epFail{bare: epStagedRevoked(pending, again)}
	}
	return cutoff, nil
}

// epBeforeKeepCheck is a test seam called right before checkKept, or a create that would keep its output, takes the
// name's lock.
var epBeforeKeepCheck func()

// checkKept decides again, under the name's lock, whether the join file of an earlier run may stay. renew cancels a
// credential under that lock and not under the output's, so what look read may be from before a renewal ended.
func (r *epRun) checkKept(addr sap.Address, makeKey bool, pub, pending string, k *epLooked) *epFail {
	if makeKey {
		pub = epStagedPub(pending)
	}
	if epBeforeKeepCheck != nil {
		epBeforeKeepCheck()
	}
	r.ctx = r.limit.next()
	var cutoff time.Time
	var f *epFail
	err := epUnderNameLock(r.ctx, r.adm, r.cfg, r.env, r.servers, addr, pub, func(ctx context.Context, rev apply.KeyRevocationTimes, rerr error) {
		if makeKey {
			cutoff, f = r.stagedRevokedFail(ctx, addr, pub, pending, rev, rerr)
		} else {
			cutoff, f = epKeyRevokedFail(ctx, r.adm, addr, pub, rev, rerr, r.reissueCmd)
		}
	})
	// The answer counts only if the lock was held to the end.
	if err != nil {
		return &epFail{code: "server", detail: admin.RewordUnavailable(err.Error()) + "; nothing was changed", again: true}
	}
	if f != nil && !f.noRoom {
		return f
	}
	k.cutoff = cutoff
	if enroll.IssuedLater(k.iat, cutoff) {
		return nil
	}
	if f != nil {
		return f
	}
	k.written, k.replace = false, true // the file is signed again, so the record needs room, as in look
	return r.noRoom(addr, pub, pending, makeKey)
}

// noRoom is the refusal when the issue record of pub has no room for another entry, else nil. A key the record refuses
// for another reason is refused for that one.
func (r *epRun) noRoom(addr sap.Address, pub, pending string, staged bool) *epFail {
	err := r.adm.CheckIssuedRoom(r.ctx, pub)
	if err == nil {
		return nil
	}
	if f := epNoRoomFail(err, pub, pending, staged, ""); f != nil {
		ref, rerr := epIssuedRefusal(r.ctx, r.adm, addr, pub)
		switch {
		case rerr != nil:
			err = rerr
		case ref != nil:
			return &epFail{refused: true, code: ref.Code, detail: ref.Detail}
		default:
			r.bothAside(f, addr, pending, staged)
			return f
		}
	}
	return &epFail{code: "server", detail: admin.RewordUnavailable(err.Error()) + "; nothing was changed"}
}

// bothAside makes the hint of f move the creds file aside too, when the staged key is the endpoint's and the creds file
// still holds the one before it: with the .pending file alone moved, the same command would refuse that creds file.
func (r *epRun) bothAside(f *epFail, addr sap.Address, pending string, staged bool) {
	if !staged || r.join || f.hint == setupFix {
		return
	}
	creds := strings.TrimSuffix(pending, ".pending")
	have, _, err := epOutUser(creds, addr, false)
	if err != nil {
		return
	}
	if cur, err := r.keyOf(addr); err != nil || cur != epStagedPub(pending) || cur == have {
		return
	}
	f.detail = strings.Replace(f.detail, "; move that file aside, ", "; move that file and "+echo.Path(creds)+" aside, ", 1)
	f.hint = epAsideHint(pending, epAsideHint(creds, r.again))
}

// appearedFail refuses, before anything changes, a file at the join file's path that is not to be replaced.
func appearedFail(outPath string) *epFail {
	return &epFail{refused: true, code: "file_exists", detail: fmt.Sprintf("%s already exists", echo.Path(outPath))}
}

// plan is look for a dry run: the number of earlier keys that would be cancelled again, or the refusal of the real run.
// Nothing is staged or signed, so a key staged earlier is read here as epStageKey reads it, and what enroll.Reissue asks
// before it records the credential is asked here: the clock, then the issue record of the key.
func (r *epRun) plan(addr sap.Address, makeKey bool, pub, outPath string, resume bool, cutoff time.Time) (again int, f *epFail) {
	k, f := r.look(addr, makeKey, pub, outPath, resume, cutoff, true)
	if f != nil {
		return 0, f
	}
	if k.written {
		return len(k.lost), nil // the real run signs and records nothing
	}
	if makeKey {
		pending := outPath + ".pending"
		staged, seed, err := epReadStaged(pending)
		clear(seed)
		if errors.Is(err, fs.ErrNotExist) {
			return len(k.lost), nil // the real run makes a new key
		}
		if err != nil {
			return 0, r.stageFail(addr, outPath, err)
		}
		pub = staged
	}
	if ref := enroll.ClockBehind(pub, time.Now().Unix(), k.cutoff); ref != nil {
		return 0, r.clockBehind(ref.Code, ref.Msg)
	}
	if ref, err := epIssuedRefusal(r.ctx, r.adm, addr, pub); err != nil {
		return 0, &epFail{code: "server", detail: admin.RewordUnavailable(err.Error())}
	} else if ref != nil {
		return 0, &epFail{refused: true, code: ref.Code, detail: ref.Detail}
	}
	return len(k.lost), nil
}

// clockBehind is the refusal of a reissue whose credential the server would refuse (enroll.ClockBehind).
func (r *epRun) clockBehind(code, detail string) *epFail {
	return &epFail{refused: true, code: code, detail: detail, wrap: true, hint: r.again}
}

// reissue gives addr a new key and writes the result: with makeKey the key is made on this host and replaces the creds
// file at outPath, else pub is signed and the JWT is written new to outPath. cutoff is epRevokedFor's for a supplied pub;
// that of a staged key is read here. It returns the new user public key.
func (r epRun) reissue(addr sap.Address, makeKey bool, pub, outPath string, resume bool, cutoff time.Time) (string, int, *policyReissued, *epFail) {
	var seed []byte
	pending := outPath + ".pending"
	// One reissue at a time per endpoint, in every key mode: enroll.Reissue and the write of the output file are one
	// step, so two runs cannot rotate the server key twice or leave the output on a key that is already revoked. The
	// lock is a file beside the endpoint's creds path (keyed by the address), held with flock; with no config
	// directory it sits beside the output file.
	if epBeforeReissueLock != nil {
		epBeforeReissueLock()
	}
	unlock, lerr := epLockOutputs(r.cfg, addr, outPath)
	if lerr != nil {
		return "", 0, nil, &epFail{bare: lerr}
	}
	defer unlock()
	// Asked before the lock too; the run that held it may have moved the directory, written the marker or cancelled the
	// supplied key since.
	if !makeKey {
		r.ctx = r.limit.next()
		// Deleted meanwhile: said as look says it, before the reads below answer for a missing record.
		if _, _, err := r.adm.UserOf(r.ctx, addr); errors.Is(err, admin.ErrNoRecord) {
			return "", 0, nil, &epFail{refused: true, code: "endpoint_missing"}
		}
		// This key alone: the earlier keys were listed and read with the first read, and are not listed again.
		read, rerr := signingRevokedAt(r.ctx, r.cfg, r.env, r.servers, pub, nil)
		after, f := epKeyRevokedFail(r.ctx, r.adm, addr, pub, read[pub], rerr, r.reissueCmd)
		if f != nil && !f.noRoom {
			return "", 0, nil, f
		}
		cutoff, r.full = after, f
		ref, res, err := epKeyUnchanged(r.ctx, r.adm, addr, pub, outPath)
		if err != nil {
			return "", 0, nil, &epFail{code: "server", detail: admin.RewordUnavailable(err.Error())}
		}
		if ref != nil {
			return "", 0, nil, &epFail{refused: true, code: ref.Code, detail: ref.Detail}
		}
		resume = res
	}
	k, f := r.look(addr, makeKey, pub, outPath, resume, cutoff, false)
	if f != nil {
		return "", 0, nil, f
	}
	if k.written {
		if f := r.checkKept(addr, makeKey, pub, pending, &k); f != nil {
			return "", 0, nil, f
		}
	}
	gen, rotating, written, replace, revokeAt, lost := k.gen, k.rotating, k.written, k.replace, k.revokeAt, k.lost
	cutoff = k.cutoff
	// The issue record of the new key is written before the revocation asks for the key directory lock: a policy apply
	// that holds it refuses the reissue here, before anything is written.
	if rotating {
		unlock, err := r.keys.Lock(epKeyLockWait)
		if errors.Is(err, ctlkeys.ErrApplyRunning) {
			return "", 0, nil, epApplyRunning()
		}
		if err == nil {
			unlock() // the revocation takes it again, and reports any other trouble with it
		}
	}
	marker := outPath + ".pending"
	made := false // this run wrote the .pending file: the marker, or the staged key
	if !makeKey && !resume {
		// The rotation is recorded before the directory moves, and removed only after the directory record is confirmed: a
		// run stopped in between is finished by the same command, which finds the marker.
		if epBeforeMarkerWrite != nil {
			epBeforeMarkerWrite()
		}
		// A marker of this rotation that an earlier run left stays; look has refused anything else, and the write does not
		// go over a file.
		if ok, _ := epMarkerMatches(outPath, pub, addr); !ok {
			m := epMarker(pub, addr, *r.restored)
			var err error
			if *r.restored {
				var saw string
				saw, err = epSawFile(outPath)
				m = fmt.Appendf(bytes.TrimSuffix(m, []byte("\n")), " %s\n", saw)
			}
			if err == nil {
				err = epWriteNew(marker, m)
			}
			if err != nil {
				return "", 0, nil, &epFail{code: "write", detail: fmt.Sprintf("cannot record the rotation in %s: %v; nothing was changed", marker, err)}
			}
			made = true
		}
	}
	if makeKey {
		var err error
		if epBeforeStage != nil {
			epBeforeStage()
		}
		if pub, seed, made, err = epStageKey(pending); err != nil {
			return "", 0, nil, r.stageFail(addr, outPath, err)
		}
		defer clear(seed)
		// A pending file that appeared since look is another run's: beside it the output is not replaced.
		if k.existed && !made {
			return "", 0, nil, appearedFail(outPath)
		}
		if epAfterStage != nil {
			epAfterStage()
		}
	}
	// keyRecorded says this run wrote the issue record of the new key under a policy: a staged key then stays.
	keyRecorded := false
	// undoMade: a run that is refused and leaves nothing to finish removes the .pending file it made.
	undoMade := func() {
		if made && !(makeKey && keyRecorded) {
			epRemovePending(outPath, addr, r.join, pub, makeKey, true)
		}
	}
	if gen == 0 {
		// Under the policy lock, as a create with no policy issues, so that the first apply neither commits during the
		// issue nor pushes without it (#2530). Under a policy the engine takes this lock (policyReissueRun).
		release, herr := policyHoldNone(r.ctx, r.cfg, r.env, r.adm)
		if herr != nil {
			undoMade()
			var pend *policyPendingError
			if errors.As(herr, &pend) {
				return "", 0, nil, &epFail{code: "policy", wrap: true, detail: "not reissued: " + pend.Error() + "; nothing was changed", hint: "mashctl policy apply --finish"}
			}
			if errors.Is(herr, errPolicyAppeared) {
				return "", 0, nil, &epFail{code: "policy", wrap: true, again: true, detail: "not reissued: " + herr.Error()}
			}
			return "", 0, nil, &epFail{code: "server", wrap: true, detail: "cannot read the policy in force: " + admin.RewordUnavailable(config.Clean(herr.Error())) + "; nothing was changed"}
		}
		defer release()
	}
	acked := 0
	// revoke cancels users in one call, under the name's lock l; again are those of them that are earlier keys. The check
	// is for exactly the keys about to be revoked: another reissue may have changed the key since the early look, so
	// this is the check that counts. A refusal revokes nothing.
	checkRevoke := func(ctx context.Context, users []string) (map[string]time.Time, error) {
		targets := make([]ctl.RevokeTarget, len(users))
		for i, k := range users {
			targets[i] = ctl.RevokeTarget{Name: addr.String(), Key: k}
		}
		times, err := ctl.CheckNotFutureIssued(ctx, r.adm, targets, revokeAt, r.stderr)
		if err != nil {
			return nil, &epFutureIssuedError{err}
		}
		return times, nil
	}
	revoke := func(ctx context.Context, l admin.NameLock, users, again []string) error {
		times, err := checkRevoke(ctx, users)
		if err != nil {
			return err
		}
		var out proofBuffer
		n, err := revokeUsers(ctx, r.cfg, r.env, r.servers, users, &out, func(u string) time.Time { return times[u] }, l.Check)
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
	}
	// cancelLost cancels, by themselves and with revoke, those earlier keys that are neither the current key nor the new
	// one. A reissue with an old key to cancel cancels them with that one instead.
	cancelLost := func(revoke func(ctx context.Context, l admin.NameLock, users, again []string) error) error {
		return r.adm.WithNameLock(r.ctx, addr, func(ctx context.Context, l admin.NameLock) error {
			cur, _, err := r.adm.UserOf(ctx, addr) // another run may have changed it since the earlier keys were read
			if err != nil {
				return err
			}
			users := epWithout(lost, cur, pub, epStagedPub(pending))
			if len(users) == 0 {
				return nil
			}
			return revoke(ctx, l, users, users)
		})
	}
	lostFail := func(err error) *epFail {
		if apply.Unapplied(err) {
			head := fmt.Sprintf("%s of %s may not be cancelled:", plural(len(lost), "an earlier key", "earlier keys"), addr)
			return &epFail{bare: unappliedRevocation(head, r.again)}
		}
		return &epFail{code: "server", again: true, detail: fmt.Sprintf("%s of %s may not be cancelled: %s",
			plural(len(lost), "an earlier key", "earlier keys"), addr, admin.RewordUnavailable(err.Error()))}
	}
	// A key in the directory that is the one to sign is not revoked by enroll.Reissue, so the lost ones are cancelled
	// here, or, under a policy, below in the engine's write.
	if gen == 0 && !rotating && len(lost) > 0 {
		r.ctx = r.limit.next()
		err := cancelLost(revoke)
		var fi *epFutureIssuedError
		if errors.As(err, &fi) || errors.Is(err, ctlkeys.ErrApplyRunning) {
			undoMade() // nothing was revoked
		}
		switch {
		case errors.As(err, &fi):
			return "", 0, nil, &epFail{refused: true, code: "future_issued", detail: fi.err.Error()}
		case errors.Is(err, ctlkeys.ErrApplyRunning):
			return "", 0, nil, epApplyRunning()
		case err != nil:
			return "", 0, nil, lostFail(err)
		}
	}
	deps := enroll.Deps{Keys: r.keys, Admin: r.adm, Account: r.acct, IssuedAfter: cutoff, Generation: func(context.Context) (int, error) { return gen, nil },
		Revoke: func(ctx context.Context, l admin.NameLock, u string) error {
			if epBeforeRevokeCheck != nil {
				epBeforeRevokeCheck()
			}
			// Another run may have changed the current key since the earlier keys were read.
			again := epWithout(lost, u, pub, epStagedPub(pending))
			return revoke(ctx, l, append([]string{u}, again...), again)
		}}
	var (
		res      enroll.Result
		err      error
		pol      *policyReissued
		writeErr error // the error of the account write of a reissue under a policy
		together int   // the earlier keys that write was for
		lockErr  error // the name lock was found lost right before a push: nothing was pushed
		// lostAlone says that this happened in the write of the earlier keys alone.
		lostAlone bool
	)
	// stillLocked checks the name lock l as the last step before a push under a policy.
	stillLocked := func(l admin.NameLock) func(context.Context) error {
		return func(ctx context.Context) error {
			err := l.Check(ctx)
			if errors.Is(err, admin.ErrLockLost) {
				lockErr = err
			}
			return err
		}
	}
	r.ctx = r.limit.next()
	issue := func() (err error) {
		if written {
			// The earlier run wrote the join file: nothing is signed or recorded.
			res.PublicKey = pub
			return nil
		}
		// Again under the policy lock: an apply may have taken the key directory lock since the check above, and no new
		// one can while this lock is held. Refused here, before the issue record is written.
		if rotating {
			unlock, lerr := r.keys.Lock(0)
			if errors.Is(lerr, ctlkeys.ErrApplyRunning) {
				return lerr
			}
			if lerr == nil {
				unlock()
			}
		}
		res, err = enrollReissue(r.ctx, deps, addr, pub)
		return err
	}
	if gen > 0 {
		// The old key is revoked by one proved push of the operator-signed account record, and the credential is signed
		// with the endpoint's scoped key: all under the engine's ledger lock. The legacy revocation is not used.
		var runErr, perr error
		pol, runErr, perr = policyReissueRun(r.ctx, r.cfg, r.env, addr, gen, r.again,
			func(scoped func(context.Context) (nkeys.KeyPair, error), push reissuePush) error {
				deps.Scoped = scoped
				// The old key and the lost ones go in one write, before the credential is published: a failure leaves the
				// staged key or the marker, and the same command does the write again.
				write := func(ctx context.Context, users, again []string, record func(context.Context) error) error {
					times, err := checkRevoke(ctx, users)
					if err != nil {
						return err
					}
					together = len(again)
					var recorded error
					err = push(ctx, users, latestFor(users, func(u string) time.Time { return times[u] }), func(ctx context.Context) error {
						recorded = record(ctx)
						return recorded
					})
					// A refusal of the record is worded as a refusal, not as a failed write.
					var full *admin.NoRoomError
					if _, refused := epRefusalOf(recorded); !refused && !errors.As(recorded, &full) && !errors.Is(err, lockErr) {
						writeErr = err
					}
					if err != nil {
						return err
					}
					for _, k := range again { // enroll records the current key itself
						ctl.MarkRevoked(ctx, r.adm, k, revokeAt, r.stderr)
					}
					*r.cancelled = len(again)
					return nil
				}
				deps.RevokeRecording = func(ctx context.Context, l admin.NameLock, u string, record func(context.Context) error) error {
					if epBeforeRevokeCheck != nil {
						epBeforeRevokeCheck()
					}
					// Another run may have changed the current key since the earlier keys were read.
					again := epWithout(lost, u, pub, epStagedPub(pending))
					check := stillLocked(l)
					return write(ctx, append([]string{u}, again...), again, func(ctx context.Context) error {
						// Asked on both sides of the record: a lost lock records nothing, and a record can take long.
						if err := check(ctx); err != nil {
							return err
						}
						if err := record(ctx); err != nil {
							return err
						}
						keyRecorded = true
						if epAfterRecord != nil {
							epAfterRecord()
						}
						return check(ctx)
					})
				}
				if !rotating && len(lost) > 0 {
					err := cancelLost(func(ctx context.Context, l admin.NameLock, users, again []string) error {
						if epBeforeRevokeCheck != nil {
							epBeforeRevokeCheck()
						}
						return write(ctx, users, again, stillLocked(l))
					})
					if err != nil {
						lostAlone = lockErr != nil && errors.Is(err, lockErr)
						return err
					}
				}
				return issue()
			})
		if perr != nil { // stopped before anything was signed or pushed
			undoMade()
			return "", 0, nil, &epFail{bare: perr}
		}
		err = runErr
		if err == nil && pol != nil {
			acked = pol.proved
			*r.proof = pol.proof
		}
	} else {
		err = issue()
	}
	if err != nil {
		if lostAlone { // worded as with no policy
			return "", 0, nil, lostFail(err)
		}
		var fi *epFutureIssuedError
		if errors.As(err, &fi) {
			undoMade()
			return "", 0, nil, &epFail{refused: true, code: "future_issued", detail: fi.err.Error()}
		}
		if errors.Is(err, ctlkeys.ErrApplyRunning) { // the lock was never taken: nothing was revoked
			undoMade()
			return "", 0, nil, epApplyRunning()
		}
		if writeErr != nil && errors.Is(err, writeErr) {
			// The account write failed. One that may be on some servers keeps the marker or the staged key, and the rerun
			// finds it.
			if policyReissueNothingPushed(writeErr) {
				undoMade()
			}
			earlier, also := 0, together
			if !rotating { // the write was for the earlier keys alone
				earlier, also = len(lost), 0
			}
			shown := policyReissueError(addr, writeErr, earlier, also, operatorKeyFile(r.cfg, r.env), r.again)
			if keyRecorded && policyReissueNothingPushed(writeErr) {
				shown = noteRecorded(shown)
			}
			return "", 0, nil, &epFail{bare: shown}
		}
		// Another run took the last room since look asked. The write refused: the old key is not cancelled. A staged key
		// stays: it may be the only copy of the live key's seed.
		if f := epNoRoomFail(err, pub, pending, makeKey, ""); f != nil {
			if !makeKey {
				undoMade()
			}
			if n := *r.cancelled; n > 0 { // the earlier keys were cancelled before the write refused
				did := strings.Join(strings.Fields(reissueAgain("this run cancelled", n, addr.String(), "accepted")), " ")
				f.detail = strings.Replace(f.detail, "nothing was changed", did, 1)
			}
			r.bothAside(f, addr, pending, makeKey) // a resumed rotation: the creds file may hold the key before
			return "", 0, nil, f
		}
		if ref, ok := epRefusalOf(err); ok {
			if ref.Code == enroll.CodeClockBehind {
				// A staged key stays: it may be the only copy of the live key's seed. The marker of a rotation that did not
				// start goes.
				if !makeKey && rotating {
					undoMade()
				}
				return "", 0, nil, r.clockBehind(ref.Code, ref.Detail)
			}
			undoMade()
			return "", 0, nil, &epFail{refused: true, code: ref.Code, detail: ref.Detail}
		}
		if apply.Unapplied(err) {
			head := fmt.Sprintf("endpoint %s may be partly reissued:", addr)
			return "", 0, nil, &epFail{bare: unappliedRevocation(head, r.again)}
		}
		return "", 0, nil, &epFail{code: "server", detail: admin.RewordUnavailable(err.Error()) + "; the endpoint may be partly reissued", again: true}
	}
	var werr error
	bak := "" // where the file that was at the output path went
	// The creds file of the config folder is replaced in place, after epCheckCreds, and so is the join file of a killed
	// run (written, replace). Any other join file (existed) is moved aside first, and the new one is written only where
	// there is none.
	if k.existed {
		bak, werr = epBackupExisting(outPath)
	}
	switch {
	case werr != nil:
	case written:
		// The join file already holds this key: nothing to write.
	case makeKey && r.join:
		werr = epPublishStagedJoin(r.base, addr, res.JWT, seed, outPath, pending, replace)
	case makeKey:
		werr = epPublishStaged(res.JWT, seed, outPath, pending, true)
	default:
		if epAfterEnroll != nil {
			epAfterEnroll()
		}
		if replace {
			// Only the file that look saw is written over, not another one that is there now.
			iat, _, ours := epMarkedJoin(outPath, res.PublicKey, addr)
			replace = ours && iat == k.iat
		}
		if j := r.base.withJWT(addr.String(), res.JWT); replace {
			werr = epReplaceJoin(j, outPath, marker)
		} else {
			werr = writeJoinFile(outPath, j)
		}
	}
	if errors.Is(werr, fs.ErrExist) {
		return "", 0, nil, &epFail{refused: true, code: "file_exists", detail: fmt.Sprintf("%s appeared while the command ran; endpoint %s was reissued but %s was not written%s", outPath, addr, outPath, oldFileNote(bak)), again: true}
	}
	if werr != nil {
		kept := ""
		if makeKey {
			kept = fmt.Sprintf("; the new key is kept in %s", pending)
		}
		return "", 0, nil, &epFail{code: "write", detail: fmt.Sprintf("endpoint %s was reissued but %s was not written (%v)%s%s", addr, outPath, werr, kept, oldFileNote(bak)), again: true}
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
		r.ctx = r.limit.next()
		cur, _, verr = r.adm.UserOf(r.ctx, addr)
	}
	if verr != nil {
		kept := ""
		if makeKey {
			kept = fmt.Sprintf(" The staged key %s was kept; the new key is not revoked.", pending)
		}
		old := ""
		if bak != "" {
			old = " (the old file is " + echo.Path(bak) + ")"
		}
		return "", 0, nil, &epFail{code: "server", detail: fmt.Sprintf("endpoint %s was reissued and %s was written%s, but the result could not be confirmed (%s) and the file was kept: run %s and compare its key with the one in the file.%s", addr, outPath, old, admin.RewordUnavailable(verr.Error()), r.show, kept), again: true}
	}
	if cur != res.PublicKey {
		// Another run may have written the path since: it is removed only while it holds this run's key.
		fate := "they were removed"
		if epOutHolds(outPath, addr, r.join, res.PublicKey) {
			os.Remove(outPath)
		} else {
			fate = fmt.Sprintf("%s does not hold them now and was left", outPath)
		}
		// This run's key is dead: the file that holds it goes, so that the next reissue does not find it.
		epRemovePending(outPath, addr, r.join, res.PublicKey, makeKey, true)
		return "", 0, nil, &epFail{code: "superseded", detail: fmt.Sprintf("another reissue changed %s's key while this one ran, so the credentials this run wrote are for a key that is no longer the endpoint's; %s%s", addr, fate, oldFileNote(bak)), again: true}
	}
	// The readback confirmed the key: the staged seed or marker is not needed any more. Removed only now, so a run
	// stopped before this point finds it and finishes without revoking the key it installed.
	if err := epRemovePending(outPath, addr, r.join, res.PublicKey, makeKey, false); err != nil {
		again := r.again
		// With the marker of a supplied key gone, the reissue is refused: the directory names that key already. A create
		// with the same key writes the output.
		if _, lerr := os.Lstat(pending); errors.Is(lerr, fs.ErrNotExist) && !makeKey && errors.Is(err, errEpUnverified) {
			again = r.createSame
		}
		return "", 0, nil, &epFail{bare: epPendingLeft(addr, "reissued", outPath, bak, again, err)}
	}
	if bak != "" {
		noteBackup(r.stderr, outPath, bak) // only now: a command that failed has named it in its error
	}
	return res.PublicKey, acked, pol, nil
}

// epNoRoomUserOf is create's read of the endpoint's record for its "no room" refusal; a test seam.
var epNoRoomUserOf = (*admin.Admin).UserOf

// epBeforeReissueLock is a test seam called before a reissue takes its locks.
var epBeforeReissueLock func()

// epBeforeMarkerWrite is a test seam called before the rotation marker is written.
var epBeforeMarkerWrite func()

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

func nothingPushed(s string) string {
	return strings.ReplaceAll(s, "nothing was changed", "nothing was pushed")
}

// noteRecorded adds to the stop of a write that pushed nothing that an earlier try of this run wrote the issue record;
// "nothing was changed" would then be false.
func noteRecorded(err error) error {
	const note = "the issue record of the new key remains; the same command uses that key"
	var b *epBare
	if errors.As(err, &b) {
		c := *b
		c.lines = nil
		for _, l := range b.lines {
			c.lines = append(c.lines, nothingPushed(l))
		}
		c.lines = append(c.lines, "  "+note)
		return &c
	}
	var e *cliframe.Error
	if errors.As(err, &e) {
		c := *e
		c.Msg = nothingPushed(c.Msg) + "; " + note
		return &c
	}
	return err
}

// stageFail is the failure of a reissue whose staged key cannot be used or written. The marker of a rotation at that
// path is refused with the hint it has beside --public-key; any other file there is moved aside and the command runs
// again.
func (r *epRun) stageFail(addr sap.Address, outPath string, err error) *epFail {
	pending := outPath + ".pending"
	if f := r.markerFail(addr, outPath); f != nil {
		return f
	}
	f := &epFail{code: "write", detail: fmt.Sprintf("cannot stage the new key in %s: %v; nothing was changed", pending, err), hint: r.again}
	if _, lerr := os.Lstat(pending); lerr == nil {
		f.hint = epAsideHint(pending, r.again)
	}
	return f
}

// epAtMarker is a test seam called once a rotation marker was read at <out>.pending, before it is judged.
var epAtMarker func()

// markerFail is the refusal of a run that makes its own key and finds a rotation marker at <out>.pending, or nil: also
// when the marker went meanwhile, and the run goes on.
func (r *epRun) markerFail(addr sap.Address, outPath string) *epFail {
	if _, _, marker := epReadMarker(outPath + ".pending"); !marker {
		return nil
	}
	if epAtMarker != nil {
		epAtMarker()
	}
	if err := epOthersPending(outPath, addr, "", r.again, r.reissueOut, r.join, r.keyOf); err != nil {
		return &epFail{bare: err}
	}
	return nil
}

// epReadStaged reads the key an earlier run left in the pending file at path. The error is fs.ErrNotExist when there is
// no file, and says what is wrong with one that cannot be used.
func epReadStaged(path string) (pub string, seed []byte, err error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", nil, err
	}
	if !fi.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%s is not a regular file; move it aside", path)
	}
	if !epOwnedByCaller(fi) {
		return "", nil, fmt.Errorf("%s is owned by another user; move it aside and run the command again", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		// A staged seed that others can read is not a secret: never revoke a working key for it.
		return "", nil, fmt.Errorf("%s has mode %04o and exposes the seed; move it aside and run the command again", path, fi.Mode().Perm())
	}
	b, err := ctlkeys.ReadOwnedFile(path, "staged seed")
	if err != nil {
		return "", nil, err
	}
	seed = bytes.TrimSpace(b)
	kp, err := nkeys.FromSeed(seed)
	if err != nil {
		clear(b)
		return "", nil, fmt.Errorf("%s does not hold a seed; move it aside", path)
	}
	defer kp.Wipe()
	pub, err = kp.PublicKey()
	return pub, seed, err
}

// epStageKey returns the key a --make-key run uses, kept in the pending file at path so a run killed at any later
// point finds the same key when it runs again. An existing pending file is read and its key reused; otherwise a new
// key is made and written (mode 0600, never over an existing file). made is true when this call wrote the file.
func epStageKey(path string) (pub string, seed []byte, made bool, err error) {
	for try := 0; try < 2; try++ {
		if pub, seed, err = epReadStaged(path); !errors.Is(err, fs.ErrNotExist) {
			return pub, seed, false, err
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
	return "", nil, false, fmt.Errorf("%s keeps appearing; move it aside and run again", path)
}

// epPublishStaged writes the creds file for jwtText and seed; pending names the staged key in an error.
// With replace the file at path is replaced, else it is never overwritten.
func epPublishStaged(jwtText string, seed []byte, path, pending string, replace bool) error {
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
	return nil
}

// epSyncDir syncs a directory; a test replaces it to record the order against the removal of the staged seed.
var epSyncDir = syncDir

// policyStop is the generation of the policy in force (0 with none), or the refusal of a reissue that cannot go on: one
// while an apply is pending, and one that cannot read the policy.
func (r epRun) policyStop() (int, *epFail) {
	gen, gerr := policyGenerationInForce(r.ctx, r.cfg, r.env, r.adm)
	var pend *policyPendingError
	if errors.As(gerr, &pend) {
		return 0, &epFail{code: "policy", detail: pend.Error(), hint: "mashctl policy apply --finish"}
	}
	if errors.Is(gerr, errPolicyBucketUnset) {
		return 0, &epFail{code: "server", wrap: true, detail: gerr.Error()}
	}
	if gerr != nil {
		return 0, &epFail{code: "server", wrap: true, detail: "cannot read the policy in force: " + admin.RewordUnavailable(config.Clean(gerr.Error())) + "; nothing was changed"}
	}
	return gen, nil
}
