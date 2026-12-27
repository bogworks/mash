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
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/joinfile"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
)

const endpointCreateUsage = `Usage: mashctl endpoint create <address> [--out PATH] [--public-key PATH]
       [--dry-run] [--json]
  address            the endpoint, as owner.group.name
  --out PATH         write a join file for another machine and install
                     nothing here
  --public-key PATH  sign this public key and make no seed; needs --out. For
                     an endpoint that made its own key with mash key create
  --dry-run          print what would change, and change nothing
  --json             print the result as JSON
  With no option the key pair is made here and <address>.creds is written to
  the config folder. Give the endpoint a role and a description afterwards
  with mashctl endpoint set.
Example:
  mashctl endpoint create acme.demo.bob
  mashctl endpoint create acme.demo.bob --out acme.demo.bob.join
`

var endpointCreateSpec = epSpec{
	name: "create", usage: endpointCreateUsage, flags: []string{"--dry-run"}, values: []string{"--out", "--public-key"},
	min: 1, max: 1, need: "the endpoint address (owner.group.name)", check: checkIssueArgs,
}

// checkIssueArgs is the check of create and reissue: the address, and --public-key only with --out.
func checkIssueArgs(in *epInput) error {
	if err := checkAddress(in); err != nil {
		return err
	}
	if _, ok := in.values["--public-key"]; ok {
		if _, ok := in.values["--out"]; !ok {
			return cliframe.Usagef("--public-key needs --out, the join file to write")
		}
	}
	return nil
}

// epRefusal is a refusal: a code for the code that decides what to do, and the sentence the person reads.
type epRefusal struct {
	Code   string
	Detail string
}

// epFail is a refusal (refused) or an error of one endpoint, by its code. Both exit 1.
type epFail struct {
	refused      bool
	code, detail string
	wrap         bool   // the message is long prose: wrap it
	again        bool   // the run did part of its work: the same command finishes it
	hint         string // a command that helps, when there is one
	bare         error  // a stop of a reissue under a policy, worded already (an *epBare or a *cliframe.Error): code and detail are not used
	cause        error  // the error behind detail, when a caller judges it; one every verb words the same way is shown so
	noHint       bool   // no command helps: drop the hint the code would get
	noRoom       bool   // the key is good and its issue record has no room: the refusal counts only for a run that signs
}

// epErrOf is the error a command reports for a refusal or failure of addr. An address that is taken or deleted is
// worded the way the specification words it, whatever the library said.
func epErrOf(addr sap.Address, code, detail string) *cliframe.Error {
	detail = strings.TrimPrefix(strings.TrimPrefix(detail, "mashctl: "), "mash: ")
	if code == "no_account_key" {
		return cliframe.Failf("no account identity key (account.nk)").WithHint("mashctl init --help")
	}
	switch code {
	case enroll.CodeAddressTaken:
		return pathFail("%s already exists", "the endpoint already exists", addr.String())
	case enroll.CodeKeyRetired:
		return pathFail("%s was deleted and its address cannot be used again", "the endpoint was deleted and its address cannot be used again", addr.String())
	case "endpoint_missing":
		return pathFail("no endpoint %s", "no endpoint", addr.String()).WithHint("mashctl endpoint list")
	}
	// A remedy that is a command goes to the hint line.
	for _, sep := range []string{"; make a new key with: ", "; make one with: "} {
		if i := strings.Index(detail, sep); i > 0 {
			return cliframe.Failf("%s", detail[:i]).WithHint(detail[i+len(sep):])
		}
	}
	switch code {
	case enroll.CodeKeyRevoked, enroll.CodePublicKeyIssued, enroll.CodeKeyUnknown:
		return cliframe.Failf("%s", detail).WithHint("mash key create --out NAME.seed")
	}
	return cliframe.Failf("%s", detail)
}

func (r *epRefusal) err(addr sap.Address) error { return epErrOf(addr, r.Code, r.Detail) }
func (f *epFail) err(addr sap.Address) *cliframe.Error {
	if e := serverFailNote(f.cause, "; nothing was changed"); e != nil {
		return e
	}
	e := epErrOf(addr, f.code, f.detail)
	if f.hint != "" || f.noHint {
		e = e.WithHint(f.hint)
	}
	if f.wrap {
		e = e.WithWrap()
	}
	return e
}

// epMovedMarker is e, the refusal code with hint, or for a refused supplied key whose rotation marker is at
// <out>.pending with the hint that moves the marker aside first: a run with another key would be told that the reissue
// of this one finishes it (epOthersPending). create and reissue both use it, after goneKey.
func epMovedMarker(t epTarget, code, hint string, e *cliframe.Error) *cliframe.Error {
	if code != enroll.CodeKeyRevoked && code != "no_room" || t.makeKey {
		return e
	}
	if marked, _ := epMarkerMatches(t.outPath, t.pub, t.addr); !marked {
		return e
	}
	if hint == setupFix {
		return e
	}
	if hint == "" || strings.HasPrefix(hint, "mash key ") {
		hint = "mash key create --out NAME.seed"
	}
	return e.WithHint(epAsideHint(t.outPath+".pending", hint))
}

// epDeletedWhy is what a refusal of a key says for a deleted address.
const epDeletedWhy = "the address was deleted and cannot be used again"

// goneKey is e, the refusal code of a key or of a full issue record, worded for a deleted address (ADR 0318): no key
// can be used there again, so it names no remedy but the move of <out>.pending, and has no hint without that file. ok is
// false for any other code, and when the address is not deleted or that cannot be told.
func (t epTarget) goneKey(code string, e *cliframe.Error) (gone *cliframe.Error, ok bool) {
	switch code {
	case enroll.CodeKeyRevoked, enroll.CodePublicKeyIssued, enroll.CodeKeyUnknown, "key_unchanged", "staged_key_revoked", "no_room":
	default:
		return e, false
	}
	if deleted, err := t.deleted(t.addr); err != nil || !deleted {
		return e, false
	}
	c := *e
	if !strings.Contains(c.Msg, epDeletedWhy) {
		for _, remedy := range []string{"; make a new key", "; move that ", "; that file was kept"} {
			c.Msg, _, _ = strings.Cut(c.Msg, remedy)
		}
		c.Msg += "; " + epDeletedWhy
	}
	hint := ""
	pending := t.outPath + ".pending"
	if _, err := os.Lstat(pending); err == nil {
		hint = epAsideHint(pending, "")
	}
	return c.WithHint(hint), true
}

// othersPending is epOthersPending for this command: a create names what createNext says once a file is moved aside.
func (t epTarget) othersPending(pub string, keyOf func(sap.Address) (string, error)) error {
	if !epOthersFile(t.outPath, t.addr, pub) {
		return nil
	}
	again := t.again
	if t.verb == "create" {
		again = t.createNext(keyOf, t.again)
	}
	return epOthersPending(t.outPath, t.addr, pub, again, t.reissueOut, t.join, keyOf)
}

// createNext is the command a create names once a file in its way is moved aside: the same command, the reissue of an
// endpoint that is there with another key (with the public key file it was given), or none for a deleted address, which
// cannot be used again. An endpoint that has t.pub already is finished by the same command: a reissue refuses that key.
// unread is the answer when the directory cannot be read.
func (t epTarget) createNext(keyOf func(sap.Address) (string, error), unread string) string {
	key, err := keyOf(t.addr)
	switch {
	case err != nil:
		return unread
	case key != "" && key == t.pub:
		return t.again
	case key != "":
		if t.pubFile != "" {
			return t.reissueOut + " " + flagWord("--public-key", t.pubFile, "PATH")
		}
		return t.reissueOut
	}
	if deleted, err := t.deleted(t.addr); err == nil && deleted {
		return ""
	}
	return t.again
}

// lostKeyWay is what a create under a policy needs to word the repair of a lost scoped key: whether the directory has
// the endpoint's record (delete answers "no endpoint" without it), and the commands, with the flags of this run.
// recorded is false when the directory could not be read, too: then only the restore is named.
type lostKeyWay struct {
	recorded      bool
	delete, apply string
}

// epTarget is what create and reissue work out from the command line and the configuration before anything is read
// from the server or written.
type epTarget struct {
	reissue string // the reissue command a refusal of a key names
	// reissueOut is the reissue command that finishes with <outPath>.pending: it keeps --out and --dry-run.
	reissueOut string
	reissueNew string // reissueOut without --dry-run, for a message that says how to get a new key
	pubFile    string // the --public-key value
	// keyOf is the directory's user key of an address, "" for one with no endpoint.
	keyOf   func(sap.Address) (string, error)
	deleted func(sap.Address) (bool, error) // whether the address was deleted; it connects as keyOf does
	verb    string                          // create or reissue
	addr    sap.Address
	cfg     config.Config
	base    joinBase
	join    bool   // --out: write a join file, install nothing here
	makeKey bool   // no --public-key: the key pair is made here
	pub     string // the public key --public-key names
	outPath string // the join file with --out, else the creds file in the config folder
	again   string // the command that finishes a run that did part of its work
	// createSame is the create with the address, output and public key of this run.
	createSame string

	nextEnvPrefix string // the settings the Next line must carry for a later session: MASH_CONFIG_DIR, and MASH_SERVER and MASH_CA when a flag gave them
	nextSetServer bool   // the flag gave a server value that cannot be printed: say to set MASH_SERVER
}

// errPolicyBucketUnset is policyGenerationInForce's error when the policy switch is on and MASH_POLICY_BUCKET is not
// set: without the bucket the policy in force cannot be read, and an issue must not guess that there is none.
var errPolicyBucketUnset = errors.New("policy is on but MASH_POLICY_BUCKET is not set; nothing was changed")

// errPolicyAppeared is a command that read no policy and found one in force when it came to write.
var errPolicyAppeared = errors.New("a policy was applied meanwhile; nothing was changed")

// policyMeanwhile words policyHoldNone's refusal of a command that read no policy in force and found one in force or
// pending under the policy lock; again is the command to run again. It is nil for any other error.
func policyMeanwhile(addr sap.Address, err error, again string) error {
	var pend *policyPendingError
	if errors.As(err, &pend) {
		return &epBare{lines: []string{"not applied: " + addr.String() + ": " + pend.Error()}, hint: "mashctl policy apply --finish"}
	}
	if !errors.Is(err, errPolicyAppeared) {
		return nil
	}
	lines := []string{"not applied: " + addr.String() + ": " + err.Error()}
	if cellwidth.String(lines[0]) >= cliframe.FoldWidth { // a long address has a line of its own
		lines = []string{"not applied: " + addr.String(), "  " + err.Error()}
	}
	return &epBare{lines: lines, hint: again}
}

// policyPendingError is policyGenerationInForce's error when no generation is in force and the first one is pending:
// the servers may hold it already, so an issue must not go as if there were no policy.
type policyPendingError struct{ generation uint64 }

func (e *policyPendingError) Error() string {
	return fmt.Sprintf("generation %d is pending, not on every server; nothing was changed", e.generation)
}

// epLoadTarget reads the configuration and the options. Nothing is written and no server is asked.
func epLoadTarget(verb string, in *epInput, g cliframe.Global, env func(string) string, lookup config.Lookup) (epTarget, error) {
	t := epTarget{addr: in.addr, verb: verb}
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return t, failErr(err)
	}
	if e := notSetUpErr(cfg, true); e != nil {
		return t, e
	}
	t.cfg = cfg
	t.nextEnvPrefix = nextEnvPrefix(cfg, env)
	t.nextSetServer = cfg.Source["servers"] == "flag:--server" && natsauth.MalformedUserinfo(cfg.URL)
	out := in.values["--out"]
	t.join = out != ""
	pk := in.values["--public-key"]
	t.makeKey = pk == ""
	words := []string{"mashctl endpoint " + verb, in.addr.String()}
	if t.join {
		words = append(words, flagWord("--out", out, "PATH"))
	}
	if pk != "" {
		words = append(words, flagWord("--public-key", pk, "PATH"))
	}
	if in.flags["--dry-run"] { // or running it would do what the person only asked to see
		words = append(words, "--dry-run")
	}
	if t.base, err = joinBaseOf(cfg); err != nil {
		if errors.Is(err, errCAFile) {
			return t, cliframe.Failf("%s", strings.TrimPrefix(err.Error(), errCAFile.Error()+": "))
		}
		other := g
		var errno syscall.Errno
		if errors.As(err, &errno) { // the CA file cannot be read: the servers stay, and --ca asks for another file
			other.CA, other.Set = "", map[string]bool{"--ca": true}
			maps.Copy(other.Set, g.Set)
			return t, cliframe.Failf("%v", err).WithHint(strings.Join(runAgain(other, in.json, words...), " "))
		}
		// --server is the placeholder alone: the one given may be what is wrong.
		other.Servers = nil
		return t, cliframe.Failf("%v", err).WithHint(strings.Join(runAgain(other, in.json, append(words, "--server URL")...), " "))
	}
	if t.join {
		t.outPath = out
		// The folder of a join file, and of its .pending staging file, is one only the user can swap files in. A
		// folder that is missing is made later, 0700.
		dir := filepath.Dir(out)
		if _, serr := os.Lstat(dir); serr == nil {
			if derr := ctlkeys.CheckParentDir(dir); derr != nil {
				return t, cliframe.Failf("the folder %s is not usable: %v; nothing was changed", dir, derr)
			}
		}
	}
	// The command to run again keeps the global flags the person gave: without them it may act on another server.
	t.again = strings.Join(runAgain(g, in.json, words...), " ")
	t.createSame = strings.Join(runAgain(g, in.json, append([]string{"mashctl endpoint create"}, words[1:]...)...), " ")
	reissue := []string{"mashctl endpoint reissue", in.addr.String()}
	if verb == "reissue" && in.flags["--dry-run"] {
		reissue = append(reissue, "--dry-run")
	}
	t.reissue = in.cmd(reissue...)
	finish := []string{"mashctl endpoint reissue", in.addr.String()}
	if t.join {
		finish = append(finish, flagWord("--out", out, "PATH"))
	}
	t.reissueNew = in.cmd(finish...)
	if in.flags["--dry-run"] {
		finish = append(finish, "--dry-run")
	}
	t.reissueOut = in.cmd(finish...)
	t.pubFile = pk
	t.keyOf = func(a sap.Address) (string, error) { // for a hint: it connects by itself, some refusals come before
		adm, ctx, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg, env)
		if err != nil {
			return "", err
		}
		defer closeAdmin()
		return epEndpointKey(ctx, adm, a)
	}
	t.deleted = func(a sap.Address) (bool, error) {
		adm, ctx, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg, env)
		if err != nil {
			return false, err
		}
		defer closeAdmin()
		return adm.IsBurned(ctx, a)
	}
	if pk != "" {
		var ref *epRefusal
		if t.pub, ref = epReadPublicKey(pk); ref != nil {
			return t, ref.err(in.addr)
		}
	}
	if !t.join {
		p, err := credsFileFor(cfg, in.addr)
		if err != nil {
			return t, cliframe.Failf("no config folder to write the credentials file in").WithHint(strings.Join(runAgain(g, in.json, append(words, flagWord("--out", in.addr.String()+".join", "PATH"))...), " "))
		}
		t.outPath = p
	}
	return t, nil
}

// epReadPublicKey reads a public key file; the content is never shown.
func epReadPublicKey(path string) (string, *epRefusal) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", &epRefusal{"public_key_unreadable", fmt.Sprintf("cannot read the public key file %s: %v", echo.Path(path), errors.Unwrap(err))}
	}
	k := strings.TrimSpace(string(b))
	if !nkeys.IsValidPublicUserKey(k) {
		return "", &epRefusal{enroll.CodePublicKeyInvalid, fmt.Sprintf("%s does not hold a NATS user public key (U, then 55 base32 characters); make one with: mash key create --out NAME.seed", path)}
	}
	return k, nil
}

// epResult is what a create or reissue did, for its output.
type epResult struct {
	planned bool
	userPub string
	acked   int
	proof   revokeProof
	rotated bool           // reissue: the old key was cancelled, so what held it is signed out
	policy  *policyCreated // a create under a policy: the account write it made, and what to print about it
	// reissued is a reissue under a policy: the account write that revoked the old key, and what to print about it.
	reissued *policyReissued

	cancelledAgain int // reissue: the earlier keys that a server still accepted and that were cancelled again (planned: would be)
}

// policyCreated is what a create under a policy did before the credential (endpoint_create_policy.go): the scoped key
// the credential is signed with, the headline of the output and the warnings that follow the join-file lines.
type policyCreated struct {
	scoped   func(context.Context) (nkeys.KeyPair, error)
	head     string
	warnings []string
	rows     []string    // how each server was proved, under the headline
	proof    revokeProof // the same, for the JSON
	release  func()      // wipes the scoped keys that were loaded and closes what the write opened
}

// epBare is a stop that prints as lines of its own, with no "error: " in front: the "not applied:" stops of a create
// under a policy (REQ-010, 3b). Nothing was changed. In JSON it is the usual {"error", "hint"} object.
type epBare struct {
	lines []string // the first line is the headline, the rest the detail, as printed
	hint  string
	whole string // a path on a line of its own in lines, indented two spaces, which is never folded
}

func (e *epBare) Error() string { return strings.TrimPrefix(e.lines[0], "not applied: ") }

// epReport writes err to the user: an epBare as its own lines, anything else as cliframe does.
func epReport(stdout, stderr io.Writer, err error, jsonOut bool) int {
	var b *epBare
	if !errors.As(err, &b) {
		return cliframe.ReportFold(stdout, stderr, err, jsonOut)
	}
	if jsonOut {
		// One sentence per line, the detail lines trimmed, and no "error: " of its own (Report adds none in JSON); a hint
		// folded over lines is one line again.
		msg := strings.TrimPrefix(strings.TrimSpace(b.lines[0]), "error: ")
		for _, l := range b.lines[1:] {
			sep := "; "
			if strings.HasSuffix(msg, ":") { // a label and what it names
				sep = " "
			}
			msg += sep + strings.TrimSpace(l)
		}
		e := cliframe.Failf("%s", msg)
		if b.hint != "" {
			e = e.WithHint(strings.ReplaceAll(b.hint, "\n  ", " "))
		}
		return cliframe.Report(stdout, stderr, e, true)
	}
	for _, l := range b.lines {
		if b.whole == "" || l != "  "+b.whole {
			l = cliframe.Fold(l)
		}
		fmt.Fprintln(stderr, l)
	}
	if b.hint != "" {
		fmt.Fprintln(stderr, "hint: "+b.hint)
	}
	return 1
}

// epCreatePolicy is the generation of the policy in force (0 none), once a create under it is shown to be possible: no
// first apply is pending, the policy can be read, and under one the operator key is there to write the account.
func epCreatePolicy(ctx context.Context, cfg config.Config, env func(string) string, adm *admin.Admin, addr sap.Address, keys *ctlkeys.Authority) (int, error) {
	gen, gerr := policyGenerationInForce(ctx, cfg, env, adm)
	var pend *policyPendingError
	if errors.As(gerr, &pend) {
		return 0, &epBare{lines: []string{"not applied: " + addr.String() + ": " + pend.Error()}, hint: "mashctl policy apply --finish"}
	}
	if errors.Is(gerr, errPolicyBucketUnset) {
		return 0, epErrOf(addr, "server", gerr.Error()).WithWrap()
	}
	if gerr != nil {
		return 0, epErrOf(addr, "server", "cannot read the policy in force: "+admin.RewordUnavailable(config.Clean(gerr.Error()))+"; nothing was changed").WithWrap()
	}
	if gen > 0 {
		if err := policyCreateStop(cfg, env, keys); err != nil {
			return 0, err
		}
	}
	return gen, nil
}

// createJSON is the JSON of create.
type createJSON struct {
	Address       string  `json:"address"`
	InstalledHere bool    `json:"installed_here"`
	Creds         *string `json:"creds"` // the credentials file installed here; null when a join file was written
	JoinFile      *string `json:"join_file"`
	DryRun        bool    `json:"dry_run"`
	// Warnings are the warnings of a create under a policy (an uncovered group, an account nearly full); absent otherwise.
	Warnings []string `json:"warnings,omitempty"`
	// The servers a create under a policy proved, by the record they apply and by the record they store.
	ProvedByApplied []string `json:"proved_by_applied_record,omitempty"`
	ProvedByStored  []string `json:"proved_by_stored_record,omitempty"`
}

// reissueJSON is the JSON of reissue.
type reissueJSON struct {
	Address  string  `json:"address"`
	JoinFile *string `json:"join_file"`
	DryRun   bool    `json:"dry_run"`

	CancelledAgain int `json:"cancelled_again,omitempty"`
	// RevocationsPutBack is as in deleteJSON.
	RevocationsPutBack int `json:"revocations_put_back,omitempty"`
}

// reissueDetailJSON is reissue's JSON with --detail. The proof arrays are here and only here, as in the text.
type reissueDetailJSON struct {
	reissueJSON
	ServersAcknowledged int      `json:"servers_acknowledged"`
	ProvedByApplied     []string `json:"proved_by_applied_record,omitempty"`
	ProvedByStored      []string `json:"proved_by_stored_record,omitempty"`
}

// reissueNextLine is the line after a reissue that cancelled the old key. With a join file nothing is installed here, so
// the next step is on the machine that uses the endpoint: mash join FILE --replace (a plain mash join is refused
// when the endpoint is installed there), then its sessions restart. With --public-key the join file holds no seed (the
// person keeps it), so mash join needs --key with it. A file path with a space or a shell metacharacter is quoted as
// one word, and Fold keeps it, and the seed file placeholder, whole.
func reissueNextLine(addr string, join, noSeed bool, file string) string {
	if join {
		// Inside a word that Fold must print as it is, each rune Fold would split at, join at or trim is held as a
		// private-use rune (the file's own private-use runes too) and put back afterwards.
		const first, last = 0xE000, 0xF8FF
		var held []rune
		keep := func(s string) string {
			return strings.Map(func(r rune) rune {
				if !unicode.IsSpace(r) && !strings.ContainsRune(",:`", r) && (r < first || r > last) {
					return r
				}
				held = append(held, r)
				return rune(first + len(held) - 1)
			}, s)
		}
		if strings.HasPrefix(file, "-") {
			file = "./" + file // or mash join would read it as a flag
		}
		cmd := "mash join " + keep(shellQuote(file))
		if noSeed {
			cmd += " --key " + keep("<your seed file>")
		}
		line := cliframe.Fold("The old credentials no longer work. Run " + cmd + " --replace on the machine that uses " + addr + " and restart its sessions.")
		return strings.Map(func(r rune) rune {
			if i := int(r) - first; i >= 0 && i < len(held) {
				return held[i]
			}
			return r
		}, line)
	}
	return cliframe.Fold("The old credentials no longer work. Restart any session using " + addr + " now.")
}

// epPrint prints the result of create or reissue: the action line and the join file line. Only reissue has a
// --detail form (servers acknowledged, and with --json a servers_acknowledged key, neither on --dry-run). Neither the
// seed nor a JWT is ever printed.
func epPrint(w io.Writer, verb string, t epTarget, res epResult, detail, jsonOut bool) {
	name := t.addr.String()
	var join, creds *string
	if t.join {
		join = &t.outPath
	} else {
		creds = &t.outPath
	}
	if jsonOut {
		if verb == "create" {
			cj := createJSON{Address: name, InstalledHere: !t.join, Creds: creds, JoinFile: join, DryRun: res.planned}
			if res.policy != nil {
				cj.Warnings = res.policy.warnings
				cj.ProvedByApplied, cj.ProvedByStored = res.policy.proof.Applied, res.policy.proof.Stored
			}
			writeJSON(w, cj)
		} else {
			r := reissueJSON{Address: name, JoinFile: join, DryRun: res.planned, CancelledAgain: res.cancelledAgain}
			if res.reissued != nil {
				r.RevocationsPutBack = res.reissued.putBack
			}
			if detail && !res.planned {
				writeJSON(w, reissueDetailJSON{reissueJSON: r, ServersAcknowledged: res.acked, ProvedByApplied: res.proof.Applied, ProvedByStored: res.proof.Stored})
			} else {
				writeJSON(w, r)
			}
		}
		return
	}
	switch {
	case res.planned && verb == "create":
		fmt.Fprintln(w, headNameOwner("Would create endpoint", t))
		return
	case res.planned:
		fmt.Fprintln(w, headNameOwner("Would reissue credentials for", t))
		if res.cancelledAgain > 0 {
			fmt.Fprintln(w, reissueAgain("Would cancel", res.cancelledAgain, name, "accepts"))
		}
		return
	case verb == "create" && res.policy != nil:
		fmt.Fprintln(w, withOwnerNote(res.policy.head, cliframe.Fold(res.policy.head), t))
		for _, r := range res.policy.rows {
			fmt.Fprintln(w, r)
		}
	case verb == "create":
		fmt.Fprintln(w, headNameOwner("Created endpoint", t))
	case res.reissued != nil:
		fmt.Fprintln(w, policyReissuedLine(name, res.reissued))
	default:
		fmt.Fprintln(w, headNameOwner("Reissued credentials for", t))
		// the old key is cancelled, so what holds it is signed out: say what to do next. The address is never the end of
		// a sentence, so a fold cannot leave a full stop on a line with it.
		if res.rotated {
			fmt.Fprintln(w, reissueNextLine(name, t.join, !t.makeKey, t.outPath))
		}
	}
	var rows []cliframe.Row
	if t.join {
		rows = append(rows, cliframe.Row{Label: "Join file", Value: t.outPath, Path: true})
	} else if verb == "create" {
		fmt.Fprintln(w, cliframe.Block(cliframe.Row{Label: "Credentials", Value: t.outPath, Path: true}))
		// the creds are installed here: the second line is for a person who starts the session themselves, and that session
		// finds the creds only in the folder they went to, so a folder other than the one mash uses by default is named; when
		// something else starts sessions on this endpoint, nothing more is needed
		fmt.Fprintf(w, "To use it from a session you start yourself:\n  %sMASH_ENDPOINT=%s claude\n", t.nextEnvPrefix, name)
		if t.nextSetServer {
			fmt.Fprintln(w, "Set MASH_SERVER there yourself, without the user and password.")
		}
	}
	if verb == "reissue" && detail {
		rows = append(rows, cliframe.Row{Label: "servers acknowledged", Value: strconv.Itoa(res.acked)})
	}
	if verb == "reissue" && detail {
		rows = append(rows, res.proof.rows()...)
	}
	if len(rows) > 0 {
		fmt.Fprintln(w, cliframe.Block(rows...))
	}
	if res.cancelledAgain > 0 {
		fmt.Fprintln(w, reissueAgain("Cancelled", res.cancelledAgain, name, "accepted"))
	}
	if res.reissued != nil && res.reissued.putBack > 0 {
		fmt.Fprintln(w, putBackLine(res.reissued.putBack))
	}
}

// reissueAgain is the line of a reissue about the n earlier keys of name that are cancelled again.
func reissueAgain(verb string, n int, name, accept string) string {
	what, them := "an earlier key", "it"
	if n > 1 {
		what, them = fmt.Sprintf("%d earlier keys", n), "them"
	}
	return cliframe.Fold(fmt.Sprintf("%s %s of %s again: a server still %s %s", verb, what, name, accept, them))
}

// headNameOwner is headName for the address of t, and when its owner is not the configured one, the line says so:
// `Created endpoint other.demo.dave (owner other, not your default acme)`. When the whole would pass 80 columns the
// name stays on the first line, as headName puts it (on the next only when it does not fit there), and the note is
// the next line, indented two spaces and split after its comma when it is too long itself. An owner the same as the
// configured one, or none configured, prints as headName does.
func headNameOwner(head string, t epTarget) string {
	name := t.addr.String()
	return withOwnerNote(head+" "+name, headName(head, name), t)
}

// withOwnerNote adds headNameOwner's note on the owner to a head line: one is the head unbroken, broken the head as it
// prints without the note.
func withOwnerNote(one, broken string, t epTarget) string {
	if t.cfg.Owner == "" || t.addr.Owner == t.cfg.Owner {
		return broken
	}
	owner, def := "(owner "+t.addr.Owner+",", "not your default "+t.cfg.Owner+")"
	if l := one + " " + owner + " " + def; cellwidth.String(l) <= cliframe.FoldWidth {
		return l
	}
	if note := "  " + owner + " " + def; cellwidth.String(note) <= cliframe.FoldWidth {
		return broken + "\n" + note
	}
	return broken + "\n  " + owner + "\n  " + def
}

// epPrintWarnings prints the warnings and hints of a create under a policy to stderr (REQ-006's rule: warning: and
// hint: lines go to stderr). JSON carries them in the "warnings" field instead.
func epPrintWarnings(stderr io.Writer, res epResult) {
	if res.policy == nil {
		return
	}
	for _, l := range res.policy.warnings {
		fmt.Fprintln(stderr, cliframe.Fold(l))
	}
}

// runEndpointCreate is `mashctl endpoint create`.
func runEndpointCreate(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	if helpAsked(args) {
		fmt.Fprint(stdout, endpointCreateUsage)
		return 0
	}
	in, err := parseEpInput(endpointCreateSpec, args, g)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonRequested(args))
	}
	t, res, err := epCreate(&in, g, env, lookup, stderr)
	if err != nil {
		paths := []string{t.outPath, in.values["--public-key"]}
		if code, done := reportIssuerStop(err, &in, g, t.cfg, env, paths, stdout, stderr); done {
			return code
		}
		err = headlined(err, paths...)
		if t.outPath != "" {
			err = epNoteKept(err, t.outPath+".pending")
		}
		return epReport(stdout, stderr, err, in.json)
	}
	epPrint(stdout, "create", t, res, false, in.json)
	if !in.json {
		epPrintWarnings(stderr, res)
	}
	return 0
}

// epBeforeStage is a test seam called after the looks at <out>.pending and before the new key is staged there.
var epBeforeStage func()

// epSigningCheck is the refusal when the key that would sign the user cannot be used; create and reissue run it before
// they change anything. No signing key configured (ErrNoSigningKey) means the identity key signs.
func epSigningCheck(keys *ctlkeys.Authority) error {
	skp, _, err := keys.Signing()
	switch {
	case err == nil:
		skp.Wipe()
	case errors.Is(err, ctlkeys.ErrSigningKeyLost): // error: / hint: from the key store, exactly
		return failErr(err)
	case !errors.Is(err, ctlkeys.ErrNoSigningKey):
		return cliframe.Failf("%s; nothing was changed", strings.TrimPrefix(err.Error(), "mashctl: ")).WithWrap().
			WithHint(setupFix)
	}
	return nil
}

// epCreate makes the endpoint, or with --dry-run checks that it could be made.
func epCreate(in *epInput, g cliframe.Global, env func(string) string, lookup config.Lookup, stderr io.Writer) (epTarget, epResult, error) {
	addr, dry := in.addr, in.flags["--dry-run"]
	t, err := epLoadTarget("create", in, g, env, lookup)
	if err != nil {
		return t, epResult{}, err
	}
	cfg, outPath, pub := t.cfg, t.outPath, t.pub
	if err := admin.CheckProvision(cfg.NameRule, addr); err != nil {
		return t, epResult{}, cliframe.Failf("%s", strings.TrimPrefix(strings.TrimPrefix(err.Error(), "mash: "), "provision: "))
	}
	var pendingKey string // the key an earlier run staged in <out>.pending
	// unverified is the command after a run whose output, read back, does not hold its key. With the .pending file of a
	// key made here gone, that key's seed is gone too and the endpoint is recorded with it: only a reissue goes on.
	unverified := func() string {
		if _, lerr := os.Lstat(t.outPath + ".pending"); lerr != nil && t.makeKey {
			return t.reissueOut
		}
		return t.again
	}
	// A refusal that leaves <out>.pending behind says how to finish or clear it.
	refuse := func(r *epRefusal) (epTarget, epResult, error) {
		e := epErrOf(addr, r.Code, r.Detail)
		if hint := epKeptHint(t, r.Code, pendingKey); hint != "" {
			e = e.WithHint(hint)
		}
		if gone, ok := t.goneKey(r.Code, e); ok {
			return t, epResult{}, gone
		}
		return t, epResult{}, epMovedMarker(t, r.Code, "", e)
	}
	// refused is the refusal of f, a key that cannot be signed.
	refused := func(f *epFail) (epTarget, epResult, error) {
		if gone, ok := t.goneKey(f.code, f.err(addr)); ok {
			return t, epResult{}, gone
		}
		if f.noHint && !f.noRoom { // no command helps, with another key either
			return t, epResult{}, f.err(addr)
		}
		return t, epResult{}, epMovedMarker(t, f.code, f.hint, f.err(addr))
	}
	fail := func(code, detail string) (epTarget, epResult, error) {
		return t, epResult{}, epErrOf(addr, code, detail)
	}
	// partial is an error after the endpoint was recorded: what is left is done by running the same command again.
	partial := func(msg string) (epTarget, epResult, error) {
		return t, epResult{}, cliframe.Failf("%s", msg).WithHint(t.again)
	}

	clockBehind := func(code, detail string) error {
		return epErrOf(addr, code, detail).WithWrap().WithHint(t.again)
	}

	// The locks of the output are held from before anything at its path is looked at until the command ends, so what is
	// read below stays so. One is the lock that reissue and renew of the address take. A dry run takes none.
	if !dry {
		unlock, lerr := epLockOutputs(cfg, addr, outPath)
		if lerr != nil {
			return t, epResult{}, lerr
		}
		defer unlock()
	}

	// A same-host run killed after it staged its key finds the pending file: it is the key to finish with.
	pending := outPath + ".pending"
	if t.makeKey {
		if _, lerr := os.Lstat(pending); lerr == nil {
			// The marker of a rotation is no staged key: it has the hint it has beside --public-key.
			if _, _, marker := epReadMarker(pending); marker {
				if epAtMarker != nil {
					epAtMarker()
				}
				// A marker that went meanwhile refuses nothing: the run goes on.
				if err := t.othersPending("", t.keyOf); err != nil {
					return t, epResult{}, err
				}
			}
		}
		if _, lerr := os.Lstat(pending); lerr == nil {
			k, seed, kerr := epReadStaged(pending) // only read: a file that is gone by now is not made again
			clear(seed)
			if kerr != nil {
				e := epErrOf(addr, "write", fmt.Sprintf("cannot use the staged key %s: %v; nothing was changed", pending, kerr))
				return t, epResult{}, e.WithHint(epAsideHint(pending, t.createNext(t.keyOf, t.again)))
			}
			pendingKey = k
		}
	}
	// credsArePending is true when the output file already holds the staged key: the earlier run may have finished.
	// Beside <out>.pending any other file at the output path is refused: only the run that the pending file is of touches
	// it. With no pending file a creds or join file there is backed up and replaced when the credentials are written
	// (decision 330); what epOutFree refuses is never replaced.
	credsArePending := false
	// A file that was not at the output path when the command looked is never written over one that appears since.
	_, atOut := os.Lstat(outPath)
	outExisted := atOut == nil
	outFree := epOutFree
	if _, lerr := os.Lstat(pending); lerr == nil {
		outFree = epPathFree
	}
	var outIat int64 // the issue time of the credential in that file
	if pendingKey != "" {
		if outExisted {
			have, iat, cerr := epOutUser(outPath, addr, t.join)
			if cerr != nil || have != pendingKey {
				return refuse(&epRefusal{"creds_exists", fmt.Sprintf("%s already exists", echo.Path(outPath))})
			}
			credsArePending, outIat = true, iat
		}
	} else if ref := outFree(outPath); ref != nil && t.join {
		return refuse(ref)
	}
	if t.makeKey {
		pub = pendingKey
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
	limit := &stepLimit{cfg: cfg, cur: ctx}
	defer limit.close()
	servers := serverCount(cfg)
	// Live and dry run, before anything is written: a --public-key run beside another run's .pending is refused.
	if !t.makeKey {
		keyOf := func(a sap.Address) (string, error) { return epEndpointKey(ctx, adm, a) }
		if err := t.othersPending(pub, keyOf); err != nil {
			return t, epResult{}, err
		}
	}

	// A creds file in the config folder for an address that is taken or deleted is that address's own: say so. A file
	// there for an address with no record is nobody's and is backed up when the new creds are written. This needs the
	// server, so it is checked here and not before.
	if !t.join && pendingKey == "" {
		if outExisted {
			burned, err := adm.IsBurned(ctx, addr)
			if err != nil {
				return fail("server", admin.RewordUnavailable(err.Error()))
			}
			if burned {
				return refuse(&epRefusal{enroll.CodeKeyRetired, ""})
			}
			switch _, _, err := adm.UserOf(ctx, addr); {
			case errors.Is(err, admin.ErrNoRecord):
				// nobody's file: backed up below, when the new creds are written, unless it is one that is never replaced
				if ref := outFree(outPath); ref != nil {
					return refuse(ref)
				}
			case err != nil:
				return fail("server", admin.RewordUnavailable(err.Error()))
			default:
				return refuse(&epRefusal{enroll.CodeAddressTaken, ""})
			}
		}
	}

	// Under a policy the revocation lookups below need the operator key too: when one fails and that key is what is
	// missing, the refusal that says what to do about it is given instead (REQ-010). The repair of a refused operator
	// key (cause) is added only under a policy too: with none in force the output stays as it was (ADR 0214).
	lookupFailed := func(cause, other error) error {
		if gen, gerr := policyGenerationInForce(ctx, cfg, env, adm); gerr == nil && gen > 0 {
			if err := policyCreateStop(cfg, env, keys); err != nil {
				return err
			}
			return markIssuerStop(cause, other)
		}
		return other
	}

	// A supplied key that the account JWT revokes is never signed, whether or not an issue record says so (a JWT
	// issued after the revocation time would authenticate). This runs in a dry run too.
	var cutoff time.Time // a credential of the key signed now must be issued later than this (epRevokedFor)
	if !t.makeKey {
		rev, rerr := keyRevokedAt(ctx, cfg, env, servers, pub, revReadFull)
		after, f := epKeyRevokedFail(ctx, adm, addr, pub, rev, rerr, t.reissue)
		if f != nil {
			if f.code == "revocation_unknown" {
				return t, epResult{}, lookupFailed(f.cause, f.err(addr))
			}
			return refused(f)
		}
		cutoff = after
	}
	// newKey is the command that makes a new key once the staged one is moved aside.
	newKey := func() string {
		return t.createNext(func(a sap.Address) (string, error) { return epEndpointKey(ctx, adm, a) }, t.reissueOut)
	}
	// changed is the refusal when another run changed the output or the staged key since this one read them.
	changed := func() error {
		return epErrOf(addr, "creds_exists", fmt.Sprintf("another run changed %s or its .pending file; nothing was changed", echo.Path(outPath))).
			WithWrap().WithHint(t.again)
	}
	// full is the refusal of a staged key with no room in its issue record, kept until it is known whether the run signs.
	var full error
	// stagedCutoff judges what was read of the staged key's revocations: the cutoff for its credentials, or the refusal.
	stagedCutoff := func(ctx context.Context, rev apply.KeyRevocationTimes, rerr error) (time.Time, error) {
		full = nil
		revoked, after, unsure, rerr := epRevokedBy(ctx, adm, addr, pendingKey, rev, rerr)
		if rerr != nil {
			return time.Time{}, lookupFailed(rerr, epStagedUnknown(pending, rerr).err(addr))
		}
		if unsure != epSure {
			detail, hint := epStagedUnsure(pending, unsure, newKey())
			e := pathHeadline(cliframe.Failf("%s", detail)).WithHint(hint)
			if unsure.noRoom() {
				full = e.WithWrap()
				return after, nil
			}
			return time.Time{}, e
		}
		if revoked {
			return time.Time{}, epStagedRevoked(pending, newKey())
		}
		return after, nil
	}
	// A staged key that the account JWT has revoked can never be used again: refuse, nothing was changed.
	if pendingKey != "" {
		rev, rerr := keyRevokedAt(ctx, cfg, env, servers, pendingKey, revReadFull)
		after, err := stagedCutoff(ctx, rev, rerr)
		if err != nil {
			return t, epResult{}, err
		}
		cutoff = after
	}
	// stillGood reads the revocations again under the name's lock, before an output with a credential issued at iat is
	// kept: renew cancels a credential under that lock, so one may have ended since the first read. It sets cutoff.
	stillGood := func(iat int64) (bool, error) {
		if epBeforeKeepCheck != nil {
			epBeforeKeepCheck()
		}
		var ferr error
		// A step of its own, as reissue has it: the wait for the lock does not use up the time of the run.
		ctx = limit.next()
		err := epUnderNameLock(ctx, adm, cfg, env, servers, addr, pendingKey, func(ctx context.Context, rev apply.KeyRevocationTimes, rerr error) {
			cutoff, ferr = stagedCutoff(ctx, rev, rerr)
		})
		// The answer counts only if the lock was held to the end.
		if err != nil {
			hint, _ := limit.hint(t.again)
			return false, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; nothing was changed").WithHint(hint)
		}
		if ferr != nil {
			// The hint of the refusal moves the file of the key this run read; another one there is not that file.
			if epStagedPub(pending) != pendingKey {
				return false, changed()
			}
			return false, ferr
		}
		return enroll.IssuedLater(iat, cutoff), nil
	}
	// A renewal since the output file was written cancelled its credential: that run is not finished, and the file, which
	// holds the staged key, is replaced.
	replaceOut := false
	if credsArePending && !enroll.IssuedLater(outIat, cutoff) {
		credsArePending, replaceOut = false, true
	}
	// The output file holds the staged key: that proves the earlier run finished only when the directory record names
	// the same key. This needs the server (accepted: a rerun that cannot reach it says so and changes nothing). No
	// record means the run was killed before the directory was written: the normal path completes it.
	if credsArePending && !dry {
		burned, err := adm.IsBurned(ctx, addr)
		if err != nil {
			return fail("server", admin.RewordUnavailable(err.Error()))
		}
		if burned {
			return refuse(&epRefusal{enroll.CodeKeyRetired, ""})
		}
		switch user, _, err := adm.UserOf(ctx, addr); {
		case errors.Is(err, admin.ErrNoRecord):
		case err != nil:
			return fail("server", admin.RewordUnavailable(err.Error()))
		case user != pendingKey:
			return refuse(&epRefusal{enroll.CodeAddressTaken, ""})
		default:
			good, err := stillGood(outIat)
			if err != nil {
				return t, epResult{}, err
			}
			if good {
				if err := epRemovePending(outPath, addr, t.join, pendingKey, t.makeKey, false); err != nil {
					return t, epResult{}, epPendingLeft(addr, "created", outPath, "", unverified(), err)
				}
				return t, epResult{userPub: pendingKey}, nil
			}
			credsArePending, replaceOut = false, true
		}
	}

	// noRoom is the refusal when err says that the key's issue record has no room, else nil.
	noRoom := func(err error) *epFail {
		reissue := ""
		user, _, uerr := epNoRoomUserOf(adm, ctx, addr)
		if uerr == nil && user == pub {
			reissue = t.reissue
			if t.makeKey {
				reissue = t.reissueNew
			}
		}
		f := epNoRoomFail(err, pub, pending, t.makeKey, reissue)
		// With the record unread the staged key may be the endpoint's key, and the file its only copy (#3158): no advice
		// to move it away.
		if f != nil && t.makeKey && f.hint != setupFix && uerr != nil && !errors.Is(uerr, admin.ErrNoRecord) {
			why := strings.TrimPrefix(admin.RewordUnavailable(uerr.Error()), "mash: ")
			f.detail = epUnsureDetail("the staged key "+pending, epNoRoom) +
				"; the endpoint's record could not be read (" + why + "), so run the same command again"
			f.hint = t.again
		}
		return f
	}

	// What gets here signs for the staged key, except a dry run that finds the earlier run finished.
	if !dry && full != nil {
		return t, epResult{}, full
	}

	if dry {
		burned, err := adm.IsBurned(ctx, addr)
		if err != nil {
			return fail("server", admin.RewordUnavailable(err.Error()))
		}
		if burned {
			return refuse(&epRefusal{enroll.CodeKeyRetired, ""})
		}
		// finished is true when the earlier run got through: the real run then reports that, and writes nothing.
		finished := false
		switch user, _, err := adm.UserOf(ctx, addr); {
		case errors.Is(err, admin.ErrNoRecord):
		case err != nil:
			return fail("server", admin.RewordUnavailable(err.Error()))
		case user != pub:
			return refuse(&epRefusal{enroll.CodeAddressTaken, ""})
		default:
			finished = credsArePending
		}
		if !finished {
			if full != nil {
				return t, epResult{}, full
			}
			if serr := epSigningCheck(keys); serr != nil { // the real run refuses here, so this one does too
				return t, epResult{}, serr
			}
			if _, err := epCreatePolicy(ctx, cfg, env, adm, addr, keys); err != nil {
				return t, epResult{}, err
			}
			if r := enroll.ClockBehind(pub, time.Now().Unix(), cutoff); r != nil {
				return t, epResult{}, clockBehind(r.Code, r.Msg)
			}
		}
		// Last, as enroll.Create asks it: after the clock.
		if pub != "" {
			if ref, err := epIssuedRefusal(ctx, adm, addr, pub); err != nil {
				return fail("server", admin.RewordUnavailable(err.Error()))
			} else if ref != nil {
				return refuse(ref)
			}
			if !finished {
				if err := adm.CheckIssuedRoom(ctx, pub); err != nil {
					if f := noRoom(err); f != nil {
						return refused(f)
					}
					return fail("server", admin.RewordUnavailable(err.Error()))
				}
			}
		}
		return t, epResult{planned: true}, nil
	}

	// The signing key is checked before anything is staged or recorded: a lost signing.nk fails every create the
	// same way, and the endpoint record enrollCreate writes first would be left without credentials.
	if serr := epSigningCheck(keys); serr != nil {
		return t, epResult{}, serr
	}

	otherRun := func() (epTarget, epResult, error) { return t, epResult{}, changed() }

	// The generation of the policy in force is read once, before anything is staged or recorded.
	gen, err := epCreatePolicy(ctx, cfg, env, adm, addr, keys)
	if err != nil {
		return t, epResult{}, err
	}

	deps := enroll.Deps{Keys: keys, Admin: adm, Account: acct, IssuedAfter: cutoff,
		Generation: func(context.Context) (int, error) { return gen, nil }}
	var seed []byte
	madePending := false
	if t.makeKey {
		// The key is made here and kept in the pending file before the directory is written, so a run killed at any
		// later point finds the same key when it runs again.
		if err := epPrepDir(filepath.Dir(outPath)); err != nil {
			return fail("write", fmt.Sprintf("the folder %s is not usable: %v; nothing was changed", filepath.Dir(outPath), err))
		}
		if epBeforeStage != nil {
			epBeforeStage()
		}
		if pub, seed, madePending, err = epStageKey(pending); err != nil {
			e := epErrOf(addr, "write", fmt.Sprintf("cannot stage the new key in %s: %v; nothing was changed", pending, err))
			if _, lerr := os.Lstat(pending); lerr == nil { // a file there is why: moved aside, the command makes a new key
				e = e.WithHint(epAsideHint(pending, t.again))
			}
			return t, epResult{}, e
		}
		defer clear(seed)
		// The key this run read was judged above; another one, or a new one because the file went, is not used. The
		// output's lock keeps another mashctl run from doing that; something else may still.
		if pendingKey != "" && pub != pendingKey {
			if madePending {
				epRemovePending(outPath, addr, t.join, pub, t.makeKey, true)
			}
			return otherRun()
		}
		// A pending file that appeared since the command looked is another run's: beside it the output is not replaced.
		if outExisted && pendingKey == "" && !madePending {
			// The file is another run's: the same command reads it, and says what to do about it.
			return t, epResult{}, epErrOf(addr, "file_exists", fmt.Sprintf("%s already exists", echo.Path(outPath))).WithHint(t.again)
		}
		if epAfterStage != nil {
			epAfterStage()
		}
	}
	// undoMade: a run that is refused and leaves nothing to finish removes the .pending file it made.
	undoMade := func() {
		if madePending {
			epRemovePending(outPath, addr, t.join, pub, t.makeKey, true)
		}
	}
	// Under a policy the address is checked first, with the refusals enroll.Create would make, so that nothing is
	// written to the account for a create that would be refused afterwards. A key this run staged is removed.
	if gen > 0 {
		if perr := enroll.Precheck(ctx, deps, addr, pub); perr != nil {
			if f := noRoom(perr); f != nil {
				return refused(f)
			}
			undoMade()
			if r, ok := epRefusalOf(perr); ok {
				return refuse(r)
			}
			return fail("server", admin.RewordUnavailable(perr.Error()))
		}
		// A credential signed now would be refused: say so before the account write. The staged key stays; enroll.Create
		// still asks it of the signed credential.
		if r := enroll.ClockBehind(pub, time.Now().Unix(), cutoff); r != nil {
			return t, epResult{}, clockBehind(r.Code, r.Msg)
		}
	}
	// issue signs the credential, records the endpoint and writes the join or creds file. Under a policy it runs as
	// the finish of the account write, under the policy lock, so that the directory record exists before the lock is
	// released.
	issue := func(ctx context.Context, written *policyCreated) (epTarget, epResult, error) {
		if written != nil {
			deps.Scoped = written.scoped
		}
		res, err := enrollCreate(ctx, deps, enroll.Request{Addr: addr, PublicKey: pub, Meta: admin.Meta{Labels: map[string]string{}}})
		if err != nil {
			// Under a policy the account was written: that is said below, and the rerun gets this refusal from Precheck.
			if f := noRoom(err); f != nil && written == nil {
				return refused(f)
			}
			if r, ok := epRefusalOf(err); ok {
				if r.Code == enroll.CodeClockBehind {
					// The staged key stays: it may be the only copy of the live key's seed.
					return t, epResult{}, clockBehind(r.Code, r.Detail)
				}
				undoMade() // the refusal is permanent
				return refuse(r)
			}
			return partial(fmt.Sprintf("endpoint %s may be recorded but its credentials were not written: %s", addr, admin.RewordUnavailable(err.Error())))
		}

		var werr error
		bak := "" // where the file that was at the output path went
		// The output of a killed run (credsArePending, replaceOut) is that run's own; any other file there is moved aside
		// first, and the new file is then written only where there is none.
		if outExisted && !credsArePending && !replaceOut {
			bak, werr = epBackupExisting(outPath)
		}
		switch {
		case werr != nil:
		case credsArePending:
			// The output already holds this key (a run killed before the directory was written): nothing to write.
		case t.makeKey && t.join:
			werr = epPublishStagedJoin(t.base, addr, res.JWT, seed, outPath, pending, replaceOut)
		case t.makeKey:
			werr = epPublishStaged(res.JWT, seed, outPath, pending, replaceOut)
		default:
			werr = writeJoinFile(outPath, t.base.withJWT(addr.String(), res.JWT))
		}
		if errors.Is(werr, fs.ErrExist) {
			return partial(fmt.Sprintf("%s appeared while the command ran; endpoint %s is recorded but %s was not written%s", outPath, addr, outPath, oldFileNote(bak)))
		}
		if werr != nil {
			return partial(fmt.Sprintf("endpoint %s is recorded but %s was not written: %v%s", addr, outPath, werr, oldFileNote(bak)))
		}
		if epAfterWrite != nil {
			epAfterWrite()
		}
		// The staged key, or with --public-key the marker of the stopped rotation this create finishes.
		if err := epRemovePending(outPath, addr, t.join, res.PublicKey, t.makeKey, false); err != nil {
			return t, epResult{}, epPendingLeft(addr, "created", outPath, bak, unverified(), err)
		}
		if bak != "" {
			noteBackup(stderr, outPath, bak) // only now: a command that failed has named it in its error
		}
		return t, epResult{userPub: res.PublicKey, policy: written}, nil
	}
	if gen == 0 {
		// Under the policy lock, so that the first apply neither commits during the issue nor pushes without it (#2530).
		release, err := policyHoldNone(ctx, cfg, env, adm)
		if err != nil {
			undoMade()
			if r := policyMeanwhile(addr, err, t.again); r != nil {
				return t, epResult{}, r
			}
			return t, epResult{}, epErrOf(addr, "server", "cannot read the policy in force: "+admin.RewordUnavailable(config.Clean(err.Error()))+"; nothing was changed").WithWrap()
		}
		defer release()
		return issue(ctx, nil)
	}
	// The endpoint's scoped key and template are written to the account, on every server, before the credential is
	// signed with that key. A write that failed returns the error to print; a key this run staged is removed when
	// nothing was changed, and kept (a rerun finishes with it) when the write may be on some servers.
	var (
		outT   epTarget
		outRes epResult
		outErr error
	)
	_, _, noRecord := adm.UserOf(ctx, addr)
	way := lostKeyWay{recorded: noRecord == nil, delete: in.cmd("mashctl endpoint delete " + addr.String()), apply: in.cmd("mashctl policy apply FILE")}
	written, keep, finished, err := policyCreateWrite(ctx, cfg, env, addr, gen, t.again, way, func(ctx context.Context, pc *policyCreated) error {
		outT, outRes, outErr = issue(ctx, pc)
		return outErr
	})
	if finished {
		defer written.release()
		return outT, outRes, outErr
	}
	if !keep {
		undoMade()
	}
	return t, epResult{}, err
}

// epKeptHint is the hint of a create or reissue refused with code while <out>.pending is there: the command that
// finishes or clears it, "" when there is no such file or the code needs none. stale is the key a create read from that
// file. Nothing is ever removed by a hint: a file in the way is moved aside, never over another one.
func epKeptHint(t epTarget, code, stale string) string {
	pending := t.outPath + ".pending"
	if _, err := os.Lstat(pending); err != nil {
		return ""
	}
	marked, _ := epMarkerMatches(t.outPath, t.pub, t.addr)
	// The hint epOthersPending gives: it asks the directory, so that it names no reissue of an endpoint that is not
	// there, and no move of a marker whose reissue can still finish.
	others := func() string {
		var e *cliframe.Error
		if errors.As(t.othersPending(t.pub, t.keyOf), &e) {
			return e.Hint
		}
		return ""
	}
	switch code {
	case "file_exists", "creds_exists": // the file at the output path is not of the run that .pending is of
		if !t.makeKey && epOthersFile(t.outPath, t.addr, t.pub) {
			return others() // moving the output aside alone would leave the file refused
		}
		if !t.join && stale != "" {
			// creds of this address with another key: the endpoint was reissued since, and reissue replaces them. With
			// no endpoint they are left over, and are moved aside.
			if _, _, err := epOutUser(t.outPath, t.addr, false); err == nil {
				if key, err := t.keyOf(t.addr); err != nil || key != "" {
					return t.reissueOut
				}
			}
		}
		again := t.again
		if t.verb == "create" {
			own := t
			if stale != "" {
				own.pub = stale // an endpoint with the staged key is this run's own
			}
			again = own.createNext(t.keyOf, t.again)
		}
		if again == "" { // a deleted address: nothing runs after a move, and the .pending file is what is cleared
			return epAsideHint(pending, "")
		}
		return epAsideHint(t.outPath, again)
	case "creds_mismatch", "creds_unreadable": // a reissue: the creds file is in the way of the run that finishes
		return epAsideHint(t.outPath, t.again)
	case enroll.CodeAddressTaken:
		if stale == "" {
			if !t.makeKey && marked { // the reissue with this public key finishes the marker
				return t.reissueOut + " " + flagWord("--public-key", t.pubFile, "PATH")
			}
			return epAsideHint(pending, "")
		}
		// The directory names another key, so the staged one is not the endpoint's: reissue takes it as the new key.
		if _, err := os.Lstat(t.outPath); err == nil {
			return epAsideHint(t.outPath, t.reissueOut)
		}
		return t.reissueOut
	case enroll.CodeKeyRetired: // neither create nor reissue can use the address again
		return epAsideHint(pending, "")
	case enroll.CodePublicKeyIssued, enroll.CodeKeyRevoked, enroll.CodeKeyUnknown:
		if t.makeKey && epStagedPub(pending) != "" { // the staged key cannot be used: the same command makes a new one
			return epAsideHint(pending, t.again)
		}
	}
	return ""
}

// epEndpointKey is the user key the directory names for a, "" for an address with no endpoint, a deleted one included.
func epEndpointKey(ctx context.Context, adm *admin.Admin, a sap.Address) (string, error) {
	burned, err := adm.IsBurned(ctx, a)
	if err != nil || burned {
		return "", err
	}
	user, _, err := adm.UserOf(ctx, a)
	if errors.Is(err, admin.ErrNoRecord) {
		return "", nil
	}
	return user, err
}

// epAsideHint is the command that moves the file at path aside, to the first of path.old, path.old.1, path.old.2 and on
// that is free, then runs then when it is set.
func epAsideHint(path, then string) string {
	if strings.HasPrefix(path, "-") {
		path = "./" + path // or mv would read it as a flag
	}
	aside := path + ".old"
	for n := 1; ; n++ {
		if _, err := os.Lstat(aside); err != nil {
			break
		}
		aside = fmt.Sprintf("%s.old.%d", path, n)
	}
	cmd := "mv -n " + againWord(path, "PATH") + " " + againWord(aside, "PATH.old")
	if then != "" {
		cmd += " && " + then
	}
	return cmd
}

// epOutUser is the user public key and the issue time of the credentials an earlier run wrote to path: the creds file,
// or with join the creds in the join file.
func epOutUser(path string, addr sap.Address, join bool) (user string, iat int64, err error) {
	read := os.ReadFile
	if join {
		read = readJoinCreds
	}
	creds, err := read(path)
	if err != nil {
		return "", 0, err
	}
	defer clear(creds)
	uc, err := epCredsClaimsOf(creds, path, addr)
	if err != nil {
		return "", 0, err
	}
	return uc.Subject, uc.IssuedAt, nil
}

// epPublishStagedJoin writes the join file for jwtText and seed; pending names the staged key in an error.
// With replace the file at path is replaced, else it is never written over an existing file.
func epPublishStagedJoin(base joinBase, addr sap.Address, jwtText string, seed []byte, path, pending string, replace bool) error {
	if epAfterEnroll != nil {
		epAfterEnroll()
	}
	creds, err := jwt.FormatUserConfig(jwtText, seed)
	if err != nil {
		return errors.New("the creds could not be formatted")
	}
	defer clear(creds)
	j := base.withCreds(addr.String(), creds)
	if replace {
		err = epReplaceJoin(j, path, pending)
	} else {
		err = writeJoinFile(path, j)
	}
	if err != nil {
		return err
	}
	return nil
}

// epReplaceJoin replaces the join file at path with j, mode 0600, and syncs the folder, so that the new file is durable
// before the pending file goes.
func epReplaceJoin(j joinFile, path, pending string) error {
	data, err := j.Encode()
	if err != nil {
		return err
	}
	defer clear(data)
	if err := epReplaceCreds(path, data); err != nil {
		return err
	}
	if err := epSyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("the join file %s was written but the directory could not be synced (%w); %s was kept", path, err, pending)
	}
	return nil
}

// epPathFree refuses an existing path (anything at all, a dangling link included).
func epPathFree(path string) *epRefusal {
	if _, err := os.Lstat(path); err == nil {
		return &epRefusal{"file_exists", fmt.Sprintf("%s already exists", echo.Path(path))}
	}
	return nil
}

// epOutFree refuses an output path that holds what is never replaced: anything but a regular file or a link to one (a
// directory, say), a file that cannot be read, and a file that holds a private key (an nkey seed or a PEM private key)
// and is neither a creds file nor a join file, because a private key is never overwritten (ADR 0213). A path with nothing at it is free.
func epOutFree(path string) *epRefusal {
	if _, err := os.Lstat(path); err != nil {
		return nil
	}
	taken := &epRefusal{"file_exists", fmt.Sprintf("%s already exists", echo.Path(path))}
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
		return taken
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return taken
	}
	defer clear(raw)
	if (holdsSeed(raw) || pemPrivateKey.Match(raw)) && !isCredsOrJoin(raw) {
		return taken
	}
	return nil
}

// pemPrivateKey is the first line of a PEM private key: a CA's or a server's, say.
var pemPrivateKey = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----`)

// holdsSeed reports whether a word of raw is an nkey seed, of any kind.
func holdsSeed(raw []byte) bool {
	notBase32 := func(r rune) bool { return (r < 'A' || r > 'Z') && (r < '2' || r > '7') }
	for _, w := range bytes.FieldsFunc(raw, notBase32) {
		if _, _, seed, err := nkeys.DecodeSeedWithAlg(w); err == nil { // DecodeSeed refuses a post-quantum seed
			clear(seed)
			return true
		}
	}
	return false
}

// isCredsOrJoin reports whether raw is a join file, or a creds file: a user JWT and a user seed.
func isCredsOrJoin(raw []byte) bool {
	if _, err := joinfile.Parse(raw); err == nil {
		return true
	}
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return false
	}
	if _, err := jwt.DecodeUserClaims(tok); err != nil {
		return false
	}
	kp, err := jwt.ParseDecoratedUserNKey(raw)
	if err != nil {
		return false
	}
	kp.Wipe()
	return true
}

// epBackupExisting moves a file that is about to be replaced to <path>.bak.<time> (decision 330): the creds and join
// files an endpoint command writes are replaced, never refused. The caller then writes path only if nothing is there,
// and says where the old file went: in the error when it fails, else with noteBackup. bak is where the file went, ""
// when it was not moved; it is set beside an error too when the file was moved and a later step failed. A path with
// nothing at it is not an error. What epOutFree refuses, put there since the command looked, is left alone: the error
// is then fs.ErrExist.
func epBackupExisting(path string) (bak string, err error) {
	if _, err := os.Lstat(path); err != nil {
		return "", nil
	}
	if ref := epOutFree(path); ref != nil {
		return "", fmt.Errorf("%s: %w", ref.Detail, fs.ErrExist)
	}
	bak, err = config.BackupAside(path)
	if bak == "" && errors.Is(err, fs.ErrNotExist) {
		return "", nil // another run moved it first: there is nothing to back up
	}
	return bak, err
}

// oldFileNote ends the error of a write that failed after the old file was moved to bak.
func oldFileNote(bak string) string {
	if bak == "" {
		return ""
	}
	return "; the old file is " + echo.Path(bak)
}

// epTemp writes data to a new 0600 temp file in dir, named after base, and returns its path. On any failure the temp
// file is removed.
func epTemp(dir, base string, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// epWriteNew writes data to a new file, mode 0600, never over an existing file: a temp file in the same directory,
// then a hard link that fails with fs.ErrExist when path exists. A run killed part-way leaves no truncated path.
func epWriteNew(path string, data []byte) error {
	tmp, err := epTemp(filepath.Dir(path), filepath.Base(path), data)
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // the temp this call made; path keeps its own link
	if err := os.Link(tmp, path); err != nil {
		return err
	}
	// The file was synced before the link; syncing the directory makes the link itself durable, so a staged seed
	// survives a crash before anything is revoked for it.
	return syncDir(filepath.Dir(path))
}

// epPrepDir makes the creds directory 0700 when it is missing and checks it is one only the user can swap files in.
func epPrepDir(dir string) error {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return ctlkeys.CheckParentDir(dir)
}

// epWriteCredsNew writes the creds file of a same-host endpoint, never over an existing file.
func epWriteCredsNew(path string, creds []byte) error {
	if err := epPrepDir(filepath.Dir(path)); err != nil {
		return err
	}
	created, err := ctlkeys.InstallFile(path, creds)
	if err != nil {
		if created {
			os.Remove(path)
		}
		return err
	}
	if !created {
		return fmt.Errorf("creds file %s exists: %w", path, fs.ErrExist)
	}
	return nil
}

// epReplaceCreds replaces the creds or join file at path: a 0600 temp file in the same directory, then a rename.
func epReplaceCreds(path string, creds []byte) error {
	dir := filepath.Dir(path)
	if err := epPrepDir(dir); err != nil {
		return err
	}
	tmp, err := epTemp(dir, filepath.Base(path), creds)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// epDepsFor builds the enrollment dependencies from the key store.
func epAccountOf(cfg config.Config, env func(string) string) (*ctlkeys.Authority, string, error) {
	keys, err := openKeys(cfg, env)
	if err != nil {
		return nil, "", err
	}
	_, acct, err := keys.Account()
	if err != nil {
		return nil, "", err
	}
	return keys, acct, nil
}

// epRefusalOf maps an enroll refusal to its report; ok is false for any other error.
func epRefusalOf(err error) (*epRefusal, bool) {
	var r *enroll.Refusal
	if errors.As(err, &r) {
		return &epRefusal{r.Code, r.Msg}, true
	}
	return nil, false
}

// epIssuedRefusal is the refusal enroll.Create would make for publicKey from the issue record, or nil. It is the same
// read and the same order as the issue record write: a key whose record may be hidden, unless addr has it already, a
// revoked key, then a key bound to another address.
func epIssuedRefusal(ctx context.Context, adm *admin.Admin, addr sap.Address, publicKey string) (*epRefusal, error) {
	rec, found, err := adm.IssuedByKey(ctx, publicKey)
	if err != nil {
		return nil, err
	}
	if !found {
		full, err := adm.IssuedHistoryFull(ctx, publicKey)
		if err != nil || !full {
			return nil, err
		}
		switch user, _, err := adm.UserOf(ctx, addr); {
		case err != nil && !errors.Is(err, admin.ErrNoRecord):
			return nil, err
		case user == publicKey:
			return nil, nil
		}
		return &epRefusal{enroll.CodeKeyUnknown, enroll.KeyUnknownMsg(publicKey)}, nil
	}
	switch {
	case rec.RevokedAt != "":
		return &epRefusal{enroll.CodeKeyRevoked, fmt.Sprintf("the public key %.8s... has been revoked; make a new key", publicKey)}, nil
	case rec.Address != addr.Flat():
		return &epRefusal{enroll.CodePublicKeyIssued, fmt.Sprintf("the public key %.8s... was already issued to another address", publicKey)}, nil
	}
	return nil, nil
}

// epKeyRevokedFail is nil when the user key pub is not revoked for addr (see epRevokedFor); rev and rerr are what the
// read of the account JWT said about pub, or why it failed. A revoked key is the
// refusal key_revoked: a JWT issued for it after the revocation time could authenticate, so it is never signed. A check
// that cannot be made is the error revocation_unknown. cutoff is epRevokedFor's: the account-wide revocation time of a
// key with no entry of its own, or the latest revocation of a key that is live although it has one, else zero. A fail
// with noRoom comes with that cutoff too.
func epKeyRevokedFail(ctx context.Context, adm *admin.Admin, addr sap.Address, pub string, rev apply.KeyRevocationTimes, rerr error, reissue string) (cutoff time.Time, fail *epFail) {
	revoked, cutoff, unsure, err := epRevokedBy(ctx, adm, addr, pub, rev, rerr)
	if err != nil {
		return time.Time{}, &epFail{code: "revocation_unknown", detail: fmt.Sprintf("cannot tell whether the public key %.8s... is revoked: %v; nothing was changed", pub, err), cause: err}
	}
	if unsure != epSure {
		f := &epFail{refused: true, code: enroll.CodeKeyRevoked, detail: epUnsureDetail(fmt.Sprintf("the public key %.8s...", pub), unsure)}
		switch unsure {
		case epNoRecord, epNoRenewal:
			f.hint = reissue
		case epNoRoom:
			f.hint = setupFix
		}
		f.wrap, f.noRoom = unsure.noRoom(), unsure.noRoom()
		f.noHint = f.hint == ""
		return cutoff, f
	}
	if revoked {
		return time.Time{}, &epFail{refused: true, code: enroll.CodeKeyRevoked, detail: fmt.Sprintf("the public key %.8s... was revoked; make a new key with: mash key create --out NAME.seed", pub)}
	}
	return cutoff, nil
}

// epStagedUnknown is the failure when the check whether the staged key in the file pending is revoked cannot be made.
func epStagedUnknown(pending string, err error) *epFail {
	return &epFail{code: "revocation_unknown", detail: fmt.Sprintf("cannot tell whether the staged key %s is revoked: %v; nothing was changed", pending, err), cause: err}
}

// epCredsUser is the user public key a creds file names, once the file is shown to be usable: it holds a user JWT
// whose name is the address and a seed whose public key is the JWT's subject. A JWT without its seed, or with another
// key's seed, is an error, never a key.
func epCredsUser(path string, addr sap.Address) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	return epCredsUserOf(raw, path, addr)
}

// epCredsUserOf is epCredsUser for creds text already read from path.
func epCredsUserOf(raw []byte, path string, addr sap.Address) (string, error) {
	uc, err := epCredsClaimsOf(raw, path, addr)
	if err != nil {
		return "", err
	}
	return uc.Subject, nil
}

// epCredsClaimsOf is the claims of the user JWT in creds text read from path, once shown usable as epCredsUser says.
func epCredsClaimsOf(raw []byte, path string, addr sap.Address) (*jwt.UserClaims, error) {
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return nil, err
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return nil, err
	}
	if uc.Name != addr.String() {
		return nil, fmt.Errorf("the JWT in %s is for %q, not %s", echo.Path(path), uc.Name, addr)
	}
	kp, err := jwt.ParseDecoratedUserNKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%s holds no usable seed: %w", path, err)
	}
	defer kp.Wipe()
	pub, err := kp.PublicKey()
	if err != nil || pub != uc.Subject {
		return nil, fmt.Errorf("the seed in %s is not the key of its JWT", path)
	}
	return uc, nil
}

// epAfterWrite is a test seam called once a create has written its output, before it is read back.
var epAfterWrite func()

// enrollCreate and enrollReissue are the library calls the commands make. Tests replace them to inject a failure
// that is not a refusal; nothing else does.
var enrollCreate = enroll.Create
var enrollReissue = enroll.Reissue

// nextEnvPrefix is what goes before MASH_ENDPOINT on the Next line, each part only when a later session in a plain shell
// would not get the same setting: "MASH_CONFIG_DIR=<dir> " when dir is not the folder mash uses with no --config-dir and
// no MASH_CONFIG_DIR, and "MASH_SERVER=<list, without user info> " and "MASH_CA=<path> " when the --server or --ca flag
// gave the value (an environment variable or config.json is there for the next command too). A relative CA path is made
// absolute. MASH_SERVER is left out when natsauth.MalformedUserinfo: what is left after masking is not the whole list.
func nextEnvPrefix(cfg config.Config, env func(string) string) string {
	var b strings.Builder
	if dir := cfg.Dir; dir != "" {
		def := config.ConfigDir(func(k string) string {
			if k == "MASH_CONFIG_DIR" {
				return ""
			}
			return env(k)
		}, env("HOME"))
		if def == "" || filepath.Clean(dir) != def {
			b.WriteString("MASH_CONFIG_DIR=" + shellQuote(dir) + " ")
		}
	}
	if cfg.Source["servers"] == "flag:--server" && cfg.URL != "" && !natsauth.MalformedUserinfo(cfg.URL) {
		server := strings.Replace(config.RedactURL(cfg.URL), "***@", "", 1) // the address only: never the user info
		b.WriteString("MASH_SERVER=" + shellQuote(server) + " ")
	}
	if cfg.Source["ca"] == "flag:--ca" && cfg.TLSCA != "" {
		ca := cfg.TLSCA
		if abs, err := filepath.Abs(ca); err == nil {
			ca = abs
		}
		b.WriteString("MASH_CA=" + shellQuote(ca) + " ")
	}
	return b.String()
}

// shellQuote writes s as one word for a POSIX shell: bare when it holds only [A-Za-z0-9_./:@%+=,-], else in single
// quotes, each single quote in s closed, escaped and reopened (quote, backslash, quote, quote).
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_./:@%+=,-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
