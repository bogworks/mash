package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/mint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

const endpointRenewUsage = `Usage: mashctl endpoint renew <address> [--wait TIME] [--again] [--dry-run]
       [--json]
  address      the endpoint, as owner.group.name
  --wait TIME  how long to wait for the endpoint to use the new credential,
               for example 30s or 2m (default 60s)
  --again      sign a new credential even when one was sent and not yet used
  --dry-run    print what would change, and change nothing
  --json       print the result as JSON
  Gives the endpoint a new credential for the key it already has, by mail to
  its inbox. When the endpoint is seen using it, the old credential is
  cancelled on every server. If that does not happen in time, this run
  cancels nothing; run the same command again to finish. An endpoint that is
  offline takes the credential when it next connects.
Example:
  mashctl endpoint renew acme.demo.bob
`

var endpointRenewSpec = epSpec{
	name: "renew", usage: endpointRenewUsage, flags: []string{"--dry-run", "--again"}, values: []string{"--wait"},
	min: 1, max: 1, need: "the endpoint address (owner.group.name)", check: checkRenewArgs,
}

const (
	// defaultRenewWait is how long renew waits for proof when --wait is not given; maxRenewWait is the most it takes.
	defaultRenewWait = 60 * time.Second
	maxRenewWait     = time.Hour

	// renewTag marks an issue record entry as a credential of renew.
	renewTag = store.IssuedTagRenew

	// The mail that carries the credential: Mash-Credential names the kind and its version, the body is the user JWT.
	renewCredentialHeader  = "Mash-Credential"
	renewCredentialVersion = "1"
	renewKindHeader        = "Mash-Kind"
	renewKindFYI           = "fyi"
)

var (
	// renewPoll is how long renew waits between two reads of the connections.
	renewPoll = 2 * time.Second
	// renewMaxFloorWait is the longest renew waits for the clock to pass the newest issue time of the key. A time further
	// ahead than that is a clock that is wrong somewhere, and is refused.
	renewMaxFloorWait = 10 * time.Second
	// renewSleep waits d, or until ctx ends; a test replaces it.
	renewSleep = func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
)

// connProbe reads the connections of the account on every server.
type connProbe func(ctx context.Context) (connScan, error)

// renewOpenProbe opens the system account connection and returns the probe that reads the connections over it; a test
// replaces it.
var renewOpenProbe = func(cfg config.Config, env func(string) string) (connProbe, func(), error) {
	account, err := credsAccountKey(cfg.AdminCreds)
	if err != nil {
		return nil, nil, err
	}
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return nil, nil, err
	}
	servers := serverCount(cfg)
	return func(ctx context.Context) (connScan, error) {
		ctx, cancel := context.WithTimeout(ctx, applyDeadline)
		defer cancel()
		return scanConnections(ctx, nc, account, servers)
	}, nc.Close, nil
}

// checkRenewArgs reads the address and --wait.
func checkRenewArgs(in *epInput) error {
	if err := checkAddress(in); err != nil {
		return err
	}
	in.wait = defaultRenewWait
	v, ok := in.values["--wait"]
	if !ok {
		return nil
	}
	bad := cliframe.Usagef("--wait needs a time such as 30s or 2m, at most 1h")
	d, err := time.ParseDuration(v)
	if n, nerr := strconv.Atoi(v); nerr == nil { // a bare number is seconds
		if n < 0 || n > int(maxRenewWait/time.Second) { // checked first: the multiplication can wrap
			return bad
		}
		d, err = time.Duration(n)*time.Second, nil
	}
	if err != nil || d < 0 || d > maxRenewWait {
		return bad
	}
	in.wait = d
	return nil
}

// renewResult is what one run of renew did.
type renewResult struct {
	planned   bool
	pending   bool // dry run: a credential was sent earlier and is waited for, not signed again
	pub       string
	iat       int64
	signed    bool // this run signed the credential
	delivered bool // the credential is in the endpoint's inbox (sent by this run or an earlier one)
	proved    bool
	revokedAt time.Time // zero when nothing was revoked
	acked     int
	failure   *cliframe.Error // why the run is not finished, for --json; nil when it is
}

// renewJSON is the JSON of renew. Error and Hint are there only when the run is not finished, with the names every
// failure has under --json.
type renewJSON struct {
	Address   string  `json:"address"`
	Key       string  `json:"key"`
	IssuedAt  *int64  `json:"iat"`
	Signed    bool    `json:"signed"`
	Delivered bool    `json:"delivered"`
	Proved    bool    `json:"proved"`
	RevokedAt *string `json:"revoked_at"`
	DryRun    bool    `json:"dry_run"`
	Error     string  `json:"error,omitempty"`
	Hint      string  `json:"hint,omitempty"`
}

// renewDetailJSON is renew's JSON with --detail.
type renewDetailJSON struct {
	renewJSON
	ServersAcknowledged int `json:"servers_acknowledged"`
}

func (r renewResult) jsonOf(addr sap.Address) renewJSON {
	j := renewJSON{Address: addr.String(), Key: r.pub, Signed: r.signed, Delivered: r.delivered, Proved: r.proved, DryRun: r.planned}
	if r.iat != 0 {
		j.IssuedAt = &r.iat
	}
	if !r.revokedAt.IsZero() {
		s := r.revokedAt.UTC().Format(time.RFC3339)
		j.RevokedAt = &s
	}
	if r.failure != nil {
		j.Error, j.Hint = r.failure.Msg, r.failure.Hint
	}
	return j
}

// runEndpointRenew is `mashctl endpoint renew` (ADR 0218).
func runEndpointRenew(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	if helpAsked(args) {
		fmt.Fprint(stdout, endpointRenewUsage)
		return 0
	}
	in, err := parseEpInput(endpointRenewSpec, args, g)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonRequested(args))
	}
	in.detail = g.Detail
	res, err := epRenew(&in, env, lookup, stderr)
	if err != nil {
		var bare *epBare
		if errors.As(err, &bare) {
			return epReport(stdout, stderr, err, in.json)
		}
		var u *renewUnfinished
		if errors.As(err, &u) && in.json {
			// the facts are the answer, with the reason; the exit code says the run is not finished
			res.failure = u.err
			printRenew(stdout, in.addr, res, g.Detail, true)
			return 1
		}
		return cliframe.ReportFold(stdout, stderr, err, in.json)
	}
	printRenew(stdout, in.addr, res, g.Detail, in.json)
	return 0
}

// renewUnfinished is the failure of a run whose facts are the --json answer: the credential was delivered and the
// endpoint was not seen using it in time, or the cancellation was pushed and could not be read back.
type renewUnfinished struct{ err *cliframe.Error }

func (e *renewUnfinished) Error() string { return e.err.Error() }
func (e *renewUnfinished) Unwrap() error { return e.err }

// printRenew writes the result of a run in the form asked for.
func printRenew(w io.Writer, addr sap.Address, res renewResult, detail, jsonOut bool) {
	if jsonOut {
		if detail && !res.planned {
			writeJSON(w, renewDetailJSON{renewJSON: res.jsonOf(addr), ServersAcknowledged: res.acked})
		} else {
			writeJSON(w, res.jsonOf(addr))
		}
		return
	}
	if res.planned {
		if res.pending {
			fmt.Fprintf(w, "Would finish renewing %s: the credential sent is not yet in use\n", addr)
		} else {
			fmt.Fprintf(w, "Would renew the credential of %s\n", addr)
		}
		return
	}
	fmt.Fprintf(w, "Renewed %s; the old credential no longer works\n", addr)
	if detail {
		fmt.Fprintln(w, cliframe.Block(
			cliframe.Row{Label: "key", Value: res.pub},
			cliframe.Row{Label: "issued", Value: time.Unix(res.iat, 0).UTC().Format(time.RFC3339)},
			cliframe.Row{Label: "old credential cancelled at", Value: res.revokedAt.UTC().Format(time.RFC3339)},
			cliframe.Row{Label: "servers acknowledged", Value: strconv.Itoa(res.acked)},
		))
	}
}

// renewRun is what one run of renew works with.
type renewRun struct {
	cfg     config.Config
	env     func(string) string
	servers int
	keys    *ctlkeys.Authority
	acct    string
	adm     *admin.Admin
	addr    sap.Address
	again   bool
	stderr  io.Writer
	global  cliframe.Global // the flags the commands a hint names must keep

	gen       int    // the generation of the policy in force, 0 with none
	noKey     bool   // a dry run under a policy without the operator key: the account is not read
	scopedPub string // under a policy, the endpoint's scoped key, set by look
	// scoped loads that key for the signature; set while the engine holds the policy lock.
	scoped func(context.Context) (nkeys.KeyPair, error)
}

// hint is the endpoint command of verb for this endpoint, with more of its own words and then the global flags.
func (r *renewRun) hint(verb string, more ...string) string {
	words := append([]string{"mashctl endpoint " + verb, r.addr.String()}, more...)
	return strings.Join(runAgain(r.global, false, words...), " ")
}

// ctx is a context for one step of the run. The deadline of the admin connection is for a short command; the wait for
// proof is longer, so each step has its own.
func (r *renewRun) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), (&stepLimit{cfg: r.cfg}).timeout())
}

// renewSeen is what the run read about the endpoint before it changes anything.
type renewSeen struct {
	pub           string
	floor         int64  // the credential is issued strictly after this Unix second
	pendingIat    int64  // the iat of a credential sent earlier and not yet cancelled-for, or 0
	pendingIssuer string // the key that signed that credential, set with pendingIat
}

// refuse is a refusal: nothing was changed.
func (r *renewRun) refuse(format string, a ...any) *cliframe.Error {
	return cliframe.Failf(format+"; nothing was changed", a...)
}

// policyRefusal words a failed read of the policy in force, or a failed hold of it, before anything is signed.
func (r *renewRun) policyRefusal(err error) *cliframe.Error {
	var pend *policyPendingError
	switch {
	case errors.As(err, &pend):
		return cliframe.Failf("%s: %s", r.addr, pend.Error()).WithHint("mashctl policy apply --finish").WithWrap()
	case errors.Is(err, errPolicyAppeared):
		return cliframe.Failf("%s: %s", r.addr, err.Error()).WithHint(r.hint("renew")).WithWrap()
	case errors.Is(err, errPolicyBucketUnset):
		return cliframe.Failf("%s", err.Error()).WithWrap()
	}
	return r.refuse("%s: cannot read the policy in force: %s", r.addr, admin.RewordUnavailable(config.Clean(err.Error()))).WithWrap()
}

// notCancelled words a policy reason that stops the cancellation: the new credential is in use by then.
func (r *renewRun) notCancelled(err error) *cliframe.Error {
	why := strings.TrimSuffix(config.Clean(admin.RewordUnavailable(err.Error())), "; nothing was changed")
	hint, then := r.hint("renew"), "run the same command again"
	var pend *policyPendingError
	if errors.As(err, &pend) {
		hint, then = "mashctl policy apply --finish", "finish the policy first, then "+then
	}
	return cliframe.Failf("%s uses the new credential, but the old one is not cancelled: %s; %s", r.addr, why, then).
		WithHint(hint).WithWrap()
}

// look reads what the run needs and refuses what renew cannot do. It changes nothing.
func (r *renewRun) look(ctx context.Context) (renewSeen, error) {
	var s renewSeen
	addr := r.addr
	burned, err := r.adm.IsBurned(ctx, addr)
	if err != nil {
		return s, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
	}
	if burned {
		return s, epErrOf(addr, enroll.CodeKeyRetired, "")
	}
	pub, acct, err := r.adm.UserOf(ctx, addr)
	if errors.Is(err, admin.ErrNoRecord) {
		return s, epErrOf(addr, "endpoint_missing", "").
			WithHint(strings.Join(runAgain(r.global, false, "mashctl endpoint list"), " "))
	}
	if err != nil {
		return s, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
	}
	s.pub = pub
	if acct != r.acct {
		return s, r.refuse("%s belongs to another account than the account key in the key store", addr)
	}
	st, err := r.adm.EndpointState(ctx, addr, false)
	if err != nil {
		return s, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
	}
	if st.Suspended {
		return s, r.refuse("%s is suspended and takes no mail", addr).WithHint(r.hint("resume"))
	}
	if st.NoInbox {
		return s, noInboxFail(addr, strings.Join(runAgain(r.global, false, "mashctl doctor"), " "))
	}
	rec, found, err := r.adm.IssuedByKey(ctx, pub)
	if err != nil {
		return s, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
	}
	switch {
	case !found:
		return s, r.refuse("the issue record has no entry for the key of %s, so an earlier credential cannot be ruled out", addr).WithHint("mashctl doctor")
	case rec.Address != addr.Flat():
		return s, r.refuse("the key of %s is recorded for another address", addr)
	case rec.RevokedAt != "":
		return s, r.refuse("the key of %s was revoked", addr).WithHint(r.hint("reissue"))
	}
	if r.gen > 0 {
		if r.scopedPub, err = policyRenewScopedKey(r.keys, addr); err != nil {
			return s, err
		}
	}
	times, _, err := r.adm.IssuedHistoryByKey(ctx, pub)
	var bad *admin.MalformedIssuedAtError
	var incomplete *admin.IncompleteHistoryError
	switch {
	case errors.As(err, &bad):
		return s, r.refuse("the issue record of %s has an entry with no readable time, so an earlier credential cannot be ruled out", addr).WithHint("mashctl doctor")
	case errors.As(err, &incomplete):
		return s, r.refuse("the issue record of %s cannot be shown to be complete, so an earlier credential cannot be ruled out", addr).WithHint("mashctl doctor")
	case err != nil:
		return s, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
	}
	var rev apply.KeyRevocationTimes
	if !r.noKey {
		if rev, err = keyRevokedAt(ctx, r.cfg, r.env, r.servers, pub, revReadFull); err != nil {
			if fail := serverFailNote(err, "; nothing was changed"); fail != nil {
				return s, fail
			}
			return s, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; nothing was changed")
		}
	}
	// A revocation at or after the newest recorded issue time (to the second) cancels every credential recorded for the
	// key: the key was revoked, whether or not the record says so (a reissue can stop between the two). A finished renewal
	// revokes at one second before its credential and passes.
	if rev.Any && rev.Latest.Unix() >= times.Max.Unix() {
		return s, r.refuse("the key of %s has a revocation dated %s, at or after its newest recorded credential, so the key was revoked", addr, rev.Latest.UTC().Format(time.RFC3339)).
			WithHint(r.hint("reissue"))
	}
	// Under a policy the cancellation is written on top of the record in force, which puts back the revocation it has
	// for the key when that one is the later: one that reaches the newest credential would cancel the new one too.
	var held time.Time
	if r.gen > 0 {
		if held, err = policyRecordRevokes(ctx, r.cfg, r.env, r.adm, pub); err != nil {
			return s, r.policyRefusal(err)
		}
		if !held.IsZero() && held.Unix() >= times.Max.Unix() {
			return s, r.refuse("the record of the policy in force has a revocation of the key of %s dated %s, at or after its newest recorded credential, so the key was revoked", addr, held.UTC().Format(time.RFC3339)).
				WithHint(r.hint("reissue")).WithWrap()
		}
	}
	s.floor = times.Max.Unix()
	// A credential sent by an earlier run and not yet used: the newest entry is a renewal nothing newer follows, it names
	// the key that signed it (without that no connection can prove it, so the run signs anew), no cancellation covers it
	// yet, and the inbox still holds its mail.
	if iat, err := time.Parse(time.RFC3339, rec.IssuedAt); err == nil && !r.again && slicesHas(rec.Tags, renewTag) && rec.Issuer != "" && iat.Equal(times.Max) &&
		(r.gen == 0 || rec.Issuer == r.scopedPub) { // under a policy only the scoped key's credential counts
		age := r.cfg.Limits.InboxMaxAge
		if age <= 0 {
			age = store.InboxMaxAge
		}
		// Covered only when every server's copy revokes the key at a time reaching the credential. After a partial
		// push the lagging servers still accept it, so the rerun finishes that push rather than signing anew.
		covered := rev.All && rev.Earliest.Unix() >= iat.Unix()-1
		if r.gen > 0 { // a push that the record in force missed is finished, not signed over
			covered = covered && !held.IsZero() && held.Unix() >= iat.Unix()-1
		}
		if !covered && time.Since(iat) < age {
			s.pendingIat, s.pendingIssuer = iat.Unix(), rec.Issuer
		}
		// The mail may be gone (evicted, deleted) or never sent (the record is written before the mail): then there is
		// nothing to wait for, and the run signs again, as --again does.
		if s.pendingIat != 0 {
			id := "credential-" + pub + "-" + strconv.FormatInt(s.pendingIat, 10)
			held, err := r.adm.HasMail(ctx, addr, renewCredentialHeader, id, iat, func(body []byte) bool {
				uc, err := jwt.DecodeUserClaims(string(body))
				return err == nil && uc.Subject == pub && uc.Issuer == rec.Issuer && uc.IssuedAt == iat.Unix()
			})
			if err != nil {
				return s, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
			}
			if !held {
				s.pendingIat = 0
			}
		}
	}
	// Room for another issue entry is needed only by a run that signs. A pending run signs nothing: it waits for the
	// credential already sent and cancels the old one, so a full history does not stop it. Truncated also means the
	// newest time may not cover every credential; for a pending run the pending entry is the newest, so that holds. A
	// covered history (a retained entry carries max_issued_at) has no such limit: the newest entry holds the key's
	// newest issue time however many older ones were dropped. A truncated history that is not covered is refused by
	// reissue and delete too, so no command is hinted for it. A run that signs is also refused when its one entry would
	// leave the history not provably complete (a bucket with no history marker), covered or not: the old credential could
	// not then be cancelled. Reissue still takes the key as it is now, so it is hinted.
	if s.pendingIat == 0 && !times.Covered && times.PushedOut {
		return s, r.refuse("the issue record of %s holds entries the administrator did not sign, and older ones may be gone, so an earlier credential cannot be ruled out; a reissue gives the endpoint a new key", addr).WithHint("mashctl endpoint reissue " + addr.String())
	}
	if s.pendingIat == 0 && !times.Covered && times.Truncated {
		return s, r.refuse("the issue record of %s is full: it keeps %d entries of one key, the oldest may have been dropped, and none of them carries the newest issue time (an older mashctl wrote them), so renew, reissue and delete all refuse this key (see docs/mashctl.md)", addr, times.Limit)
	}
	if s.pendingIat == 0 && !times.Covered && times.Limit > 0 && times.Revisions+1 >= times.Limit {
		return s, r.refuse("the issue record of %s is full for renew: it keeps %d entries of one key, renew leaves the last one free, and none of them carries the newest issue time (an older mashctl wrote them); a reissue gives the endpoint a new key", addr, times.Limit).WithHint(r.hint("reissue"))
	}
	if s.pendingIat == 0 && times.NextUnprovable {
		return s, r.noRoom()
	}
	return s, nil
}

// noRoom is the refusal of a renewal whose entry has no room in the key's issue record.
func (r *renewRun) noRoom() error {
	return r.refuse("the issue record of %s has no room for a renewal: its bucket has no history marker, so with one more entry mashctl could not show that the history is complete, and could not cancel the old credential; a reissue gives the endpoint a new key", r.addr).WithHint(r.hint("reissue"))
}

func slicesHas(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// epRenew renews the credential of the endpoint and, once it is seen in use, cancels the old one.
func epRenew(in *epInput, env func(string) string, lookup config.Lookup, stderr io.Writer) (renewResult, error) {
	addr := in.addr
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return renewResult{}, failErr(err)
	}
	if e := notSetUpErr(cfg, true); e != nil {
		return renewResult{}, e
	}
	keys, acct, err := epAccountOf(cfg, env)
	if err != nil {
		return renewResult{}, epErrOf(addr, "no_account_key", err.Error())
	}
	announceTarget(cfg, env, stderr, in.detail)
	adm, _, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg, env)
	if err != nil {
		if f := serverAddrNote(err, unchangedNote(in.flags["--dry-run"])); f != nil {
			return renewResult{}, f
		}
		if fail := serverFailNote(err, "; nothing was changed"); fail != nil {
			return renewResult{}, fail
		}
		return renewResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; nothing was changed")
	}
	defer closeAdmin()
	r := &renewRun{cfg: cfg, env: env, servers: serverCount(cfg), keys: keys, acct: acct, adm: adm, addr: addr,
		again: in.flags["--again"], stderr: stderr, global: in.global}

	ctx, cancel := r.ctx()
	defer cancel()
	// The generation of the policy in force says which key signs the endpoint: without it nothing is signed.
	if r.gen, err = policyGenerationInForce(ctx, cfg, env, adm); err != nil {
		return renewResult{}, r.policyRefusal(err)
	}
	if r.gen > 0 {
		// The operator key writes the account. A dry run needs no key, and says what it did not check.
		if err := policyRenewStop(cfg, env, keys); err != nil {
			if _, _, kerr := keys.Operator(); !in.flags["--dry-run"] || !errors.Is(kerr, ctlkeys.ErrNoOperatorKey) {
				return renewResult{}, err
			}
			r.noKey = true
		}
	}
	seen, err := r.look(ctx)
	cancel()
	if err != nil {
		return renewResult{}, err
	}
	if in.flags["--dry-run"] {
		if r.gen > 0 { // a real run is refused these by the engine, under its lock
			ctx, cancel := r.ctx()
			defer cancel()
			if err := policyRenewDryRun(ctx, cfg, env, adm, addr, r.gen, r.hint("renew")); err != nil {
				return renewResult{}, err
			}
		}
		if r.noKey {
			fmt.Fprintln(stderr, cliframe.Fold("warning: the servers and the keys of "+addr.String()+" were not checked: under a policy that needs the operator key"))
		}
		return renewResult{planned: true, pending: seen.pendingIat != 0, pub: seen.pub}, nil
	}
	// Proof is read from the connections of the account, so the system account credentials are needed: say so before
	// anything is signed.
	probe, closeProbe, err := renewOpenProbe(cfg, env)
	if err != nil {
		if fail := serverFailNote(err, "; nothing was changed"); fail != nil {
			return renewResult{}, fail
		}
		return renewResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; nothing was changed")
	}
	defer closeProbe()

	// One renewal of an endpoint at a time on this host; the same lock as reissue takes. It is held while the credential
	// is signed and sent, and released before the wait for proof: the endpoint takes the same lock to swap its creds
	// file (internal/credswap) and gives up after 10 s, and when mashctl and the endpoint share a config directory a
	// lock held through the wait would keep the endpoint from ever taking the new credential. A reissue or delete during
	// the wait, on this host or another, is caught by revokeOld: it takes the endpoint's name lock, which they revoke
	// under, and reads the key and the revocations again before it pushes.
	unlock := func() {}
	if lockPath, lerr := credsFileFor(cfg, addr); lerr == nil {
		lockPath += ".lock"
		if err := epPrepDir(parentDir(lockPath)); err != nil {
			return renewResult{}, cliframe.Failf("the directory for the lock is not usable: %v; nothing was changed", err)
		}
		u, lerr := epLock(lockPath)
		switch {
		case errors.Is(lerr, errEpBusy) || errors.Is(lerr, errEpOldLock):
			return renewResult{}, r.refuse("another reissue or renewal of %s holds the lock; run this again later", addr)
		case lerr != nil:
			return renewResult{}, cliframe.Failf("cannot take the lock %s: %v; nothing was changed", lockPath, lerr)
		}
		unlock = u
	}

	res := renewResult{pub: seen.pub}
	var uc *jwt.UserClaims
	if seen.pendingIat == 0 {
		uc, err = r.signNew(seen.pub)
		unlock()
		if err != nil {
			return res, err
		}
		res.signed, res.delivered, res.iat = true, true, uc.IssuedAt
		seen.pendingIat = uc.IssuedAt
	} else {
		unlock()
		res.delivered, res.iat = true, seen.pendingIat
	}
	issuer := seen.pendingIssuer // a pending rerun: from the record
	if uc != nil {
		issuer = uc.Issuer
	}

	var readErr error
	res.proved, readErr = r.waitProof(probe, seen.pub, issuer, res.iat, in.wait)
	if !res.proved {
		return res, &renewUnfinished{r.notProved(res, readErr)}
	}
	return r.revokeOld(res)
}

// parentDir is the directory of path.
func parentDir(path string) string {
	if i := strings.LastIndexByte(path, '/'); i > 0 {
		return path[:i]
	}
	return "."
}

// signNew is signAndSend under the policy lock, so that the policy read at the start is the one in force when the
// credential is signed. Lock order: the policy lock, then the name's lock, then the key directory lock.
func (r *renewRun) signNew(pub string) (*jwt.UserClaims, error) {
	ctx, cancel := r.ctx()
	defer cancel()
	if r.gen == 0 {
		release, err := policyHoldNone(ctx, r.cfg, r.env, r.adm)
		if err != nil {
			return nil, r.policyRefusal(err)
		}
		defer release()
		return r.signAndSend(pub)
	}
	var uc *jwt.UserClaims
	_, runErr, err := policyReissueRun(ctx, r.cfg, r.env, r.addr, r.gen, r.hint("renew"),
		func(scoped func(context.Context) (nkeys.KeyPair, error), _ reissuePush) error {
			r.scoped = scoped
			defer func() { r.scoped = nil }()
			var err error
			uc, err = r.signAndSend(pub)
			return err
		})
	if err != nil {
		return nil, err
	}
	return uc, runErr
}

// signAndSend signs the new credential under the name's lock, records it, and mails it to the endpoint. The record is
// written before the mail is sent, and stays when the send fails: a rerun that does not find the mail signs again. pub
// is the key read before the lock.
func (r *renewRun) signAndSend(pub string) (*jwt.UserClaims, error) {
	addr := r.addr
	ctx, cancel := r.ctx()
	defer cancel()
	var uc *jwt.UserClaims
	var tok string
	err := r.adm.WithNameLock(ctx, addr, func(ctx context.Context, l admin.NameLock) error {
		// The key and the issue times are read again under the lock: this is the read that counts.
		seen, err := r.look(ctx)
		if err != nil {
			return err
		}
		if seen.pub != pub {
			return r.refuse("the key of %s changed while this command ran", addr)
		}
		if seen.pendingIat != 0 {
			return r.refuse("another run of renew sent a credential to %s while this one started; run this again", addr)
		}
		if uc, tok, err = r.sign(ctx, seen); err != nil {
			return err
		}
		rec := store.Issued{PublicKey: seen.pub, Address: addr.Flat(), Owner: addr.Owner, Kind: store.IssuedEndpoint,
			Tags: []string{renewTag}, Purpose: store.PurposeIssue, IssuedAt: time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339),
			Issuer: uc.Issuer, Generation: r.gen}
		if err := l.Check(ctx); err != nil {
			return epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; the credential was not sent")
		}
		if err := r.adm.RecordIssuedChecked(ctx, rec); err != nil {
			var full *admin.NoRoomError
			switch {
			case errors.As(err, &full): // another run took the last room since look asked
				return r.noRoom()
			case errors.Is(err, store.ErrKeyRevoked):
				return r.refuse("the key of %s was revoked", addr)
			case errors.Is(err, store.ErrKeyBoundElsewhere):
				return r.refuse("the key of %s is recorded for another address", addr)
			}
			return epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; the credential was not sent")
		}
		if err := l.Check(ctx); err != nil {
			return epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; the credential was not sent")
		}
		hdr := nats.Header{}
		hdr.Set(renewCredentialHeader, renewCredentialVersion)
		hdr.Set(renewKindHeader, renewKindFYI)
		hdr.Set(jetstream.MsgIDHeader, "credential-"+seen.pub+"-"+strconv.FormatInt(uc.IssuedAt, 10))
		if _, err := r.adm.PublishMail(ctx, addr, hdr, []byte(tok)); err != nil {
			if errors.Is(err, admin.ErrDuplicateMail) {
				return cliframe.Failf("another message in the inbox of %s already used the id of this credential, so it was not sent and nothing was cancelled; run the command with --again", addr).
					WithHint(r.hint("renew", "--again")).WithWrap()
			}
			if errors.Is(err, admin.ErrInboxTakesNoMail) {
				return cliframe.Failf("the inbox of %s takes no mail now; the credential was not sent and the old one still works", addr)
			}
			// An error does not prove the server did not store the mail.
			return cliframe.Failf("the credential may not have been sent to %s: %s; the old one still works; run the same command again", addr, config.Clean(admin.RewordUnavailable(err.Error()))).
				WithHint(r.hint("renew")).WithWrap()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return uc, nil
}

// sign signs the credential for the endpoint's key, with the key that signs it today: with no policy the account's,
// with the permissions of its address; under a policy the endpoint's scoped key, whose template in the account names
// the permissions. Its iat is strictly later than every issue time of the key in the record (look has refused a key with a
// revocation that late): the run waits for the clock to pass that time, then reads the iat back from the token. ctx is
// the name lock's, so the wait ends before the lock does.
func (r *renewRun) sign(ctx context.Context, seen renewSeen) (*jwt.UserClaims, string, error) {
	now := time.Now().Unix()
	if seen.floor-now > int64(renewMaxFloorWait/time.Second) {
		return nil, "", r.refuse("the newest credential of the key of %s is dated %s, in the future: fix the clock of the machine that made it", r.addr,
			time.Unix(seen.floor, 0).UTC().Format(time.RFC3339))
	}
	signUser := func() (string, string, error) { return mint.SignUser(r.keys, r.addr, seen.pub) }
	if r.gen > 0 { // never the account's key: it would give back what the policy took away
		if r.scoped == nil {
			return nil, "", cliframe.Failf("no scoped key to sign with; nothing was changed")
		}
		kp, err := r.scoped(ctx)
		if err != nil {
			return nil, "", cliframe.Failf("cannot read the scoped key of %s: %s; nothing was changed", r.addr, config.Clean(err.Error())).WithWrap()
		}
		signUser = func() (string, string, error) {
			tok, err := mint.SignScopedUser(kp, r.acct, r.addr.String(), seen.pub)
			return tok, r.acct, err
		}
	}
	for try := 0; try < 3; try++ {
		if wait := time.Until(time.Unix(seen.floor+1, 0)); wait > 0 {
			if err := renewSleep(ctx, wait); err != nil {
				return nil, "", err
			}
		}
		tok, acct, err := signUser()
		if err != nil {
			return nil, "", cliframe.Failf("cannot sign the credential: %v; nothing was changed", err)
		}
		if acct != r.acct {
			return nil, "", r.refuse("the key store signs for another account than %s belongs to", r.addr)
		}
		uc, err := jwt.DecodeUserClaims(tok)
		if err != nil {
			return nil, "", cliframe.Failf("the signed credential cannot be read back: %v; nothing was changed", err)
		}
		if uc.IssuedAt > seen.floor {
			return uc, tok, nil
		}
	}
	return nil, "", r.refuse("the credential for %s was not issued after the newest issue time of its key: check this machine's clock", r.addr)
}

// waitProof reads the connections until the endpoint is seen using the credential (key, issuer and iat match) or wait
// has passed. No read runs past wait, and what a read shows after it does not count; a wait of 0 is one read, bounded by
// applyDeadline. A read that fails counts as not seen; when every read failed, the last error is returned.
func (r *renewRun) waitProof(probe connProbe, pub, issuer string, iat int64, wait time.Duration) (bool, error) {
	end := time.Now().Add(wait)
	bound := end
	if wait <= 0 {
		bound = end.Add(applyDeadline)
	}
	ctx, cancel := context.WithDeadline(context.Background(), bound)
	defer cancel()
	read := false
	var last error
	for {
		sc, err := probe(ctx)
		if err != nil {
			last = err
		} else {
			read = true
			if !time.Now().After(bound) && connectedWith(sc, pub, issuer, iat) {
				return true, nil
			}
		}
		left := time.Until(end)
		if left <= 0 || renewSleep(ctx, min(renewPoll, left)) != nil || !time.Now().Before(end) {
			if read {
				last = nil
			}
			return false, last
		}
	}
}

// connectedWith reports whether some server shows a connection of the key pub whose JWT was signed by issuer and issued
// at iat. The key alone is not proof: the old credential has the same key. No issuer proves nothing.
func connectedWith(sc connScan, pub, issuer string, iat int64) bool {
	for _, s := range sc.Conns {
		for _, c := range s.Conns {
			if c.Key == pub && issuer != "" && c.IssuerKey == issuer && c.IssuedAt == iat {
				return true
			}
		}
	}
	return false
}

// notProved words a wait that ended without proof. The directory and the servers' revocations are read again, since
// an earlier run, a reissue or a delete may have cancelled the old credential. connErr is set when the connections
// could never be read.
func (r *renewRun) notProved(res renewResult, connErr error) *cliframe.Error {
	addr := r.addr
	ctx, cancel := r.ctx()
	defer cancel()
	tail := ""
	if connErr != nil {
		tail = "; the connections could not be read: " + config.Clean(connErr.Error())
	}
	again := r.hint("renew")
	unknown := func(err error) *cliframe.Error {
		return cliframe.Failf("%s has not been seen using the new credential in time, and it is not known whether the old credential still works everywhere: %s; run the same command again%s", addr, config.Clean(admin.RewordUnavailable(err.Error())), tail).
			WithHint(again).WithWrap()
	}
	changed := func(what string) *cliframe.Error {
		return cliframe.Failf("%s has not been seen using the new credential: %s while this command waited; this run cancelled nothing%s", addr, what, tail).WithWrap()
	}
	cur, _, err := r.adm.UserOf(ctx, addr)
	switch {
	case errors.Is(err, admin.ErrNoRecord):
		return changed("the endpoint was removed")
	case err != nil:
		return unknown(err)
	case cur != res.pub:
		return changed("its key changed (the new credential is for the replaced key)")
	}
	rec, _, err := r.adm.IssuedByKey(ctx, res.pub)
	if err != nil {
		return unknown(err)
	}
	if rec.RevokedAt != "" {
		return r.keyRevoked(ctx, changed("its key was revoked"))
	}
	rev, err := keyRevokedAt(ctx, r.cfg, r.env, r.servers, res.pub, revReadFull)
	switch {
	case err != nil:
		return unknown(err)
	case rev.Any && rev.Latest.Unix() >= res.iat:
		return r.keyRevoked(ctx, changed("its key was revoked"))
	case rev.Any && rev.Latest.Unix() >= res.iat-1:
		return cliframe.Failf("%s has not been seen using the new credential in time, and at least one server has already cancelled the old credential; run the same command again%s", addr, tail).
			WithHint(again).WithWrap()
	}
	return cliframe.Failf("%s has not been seen using the new credential in time: nothing was cancelled and the old credential still works; if the endpoint is offline it takes the new one when it next connects; if it cannot connect with the new one, mashctl endpoint reissue and a join file recover it%s", addr, tail).
		WithHint(again).WithWrap()
}

// keyRevoked is e, a refusal because the key of the endpoint was revoked, with the reissue hint. For an address deleted
// while the run went on, which no reissue can use again, e says so and has no hint (ADR 0318).
func (r *renewRun) keyRevoked(ctx context.Context, e *cliframe.Error) *cliframe.Error {
	if deleted, err := r.adm.IsBurned(ctx, r.addr); err != nil || !deleted {
		return e.WithHint(r.hint("reissue"))
	}
	c := *e
	c.Msg += "; " + epDeletedWhy
	return &c
}

// revokeOld cancels the old credential once the new one is proved. The policy lock is held around the cancellation
// and was not held during the wait: with no policy so that none comes into force meanwhile, under one by the engine,
// which makes the account write. The read-back runs after the locks are released, with its own time: the push can use
// most of the lock's.
func (r *renewRun) revokeOld(res renewResult) (renewResult, error) {
	var acked int
	if r.gen == 0 {
		hctx, hcancel := r.ctx()
		defer hcancel()
		release, err := policyHoldNone(hctx, r.cfg, r.env, r.adm)
		if err != nil {
			return res, r.notCancelled(err)
		}
		// Not r.ctx(): the wait for the lock must not use up the time of the revocation. The lock bounds it further.
		ctx, cancel := context.WithTimeout(context.Background(), applyDeadline)
		defer cancel()
		acked, err = r.cancelOld(ctx, res, nil)
		release()
		if err != nil {
			return res, err
		}
		return r.confirmRevoked(res, acked)
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyDeadline)
	defer cancel()
	out, ran, err := policyRenewCancel(ctx, r.cfg, r.addr, r.gen, func(ctx context.Context, push reissuePush) error {
		_, err := r.cancelOld(ctx, res, push)
		return err
	})
	switch {
	case !ran:
		return res, r.notCancelled(err)
	case err != nil:
		return res, err
	}
	if out != nil {
		acked = out.proved
		if out.putBack > 0 {
			fmt.Fprintln(r.stderr, putBackLine(out.putBack))
		}
	}
	return r.confirmRevoked(res, acked)
}

// cancelOld runs revokeOldLocked under the endpoint's name lock, the one reissue and delete revoke under, so neither
// can revoke between what is read and what is pushed.
func (r *renewRun) cancelOld(ctx context.Context, res renewResult, push reissuePush) (int, error) {
	addr := r.addr
	locked := false
	acked := 0
	err := r.adm.WithNameLock(ctx, addr, func(ctx context.Context, l admin.NameLock) error {
		locked = true
		var err error
		acked, err = r.revokeOldLocked(ctx, l, res, push)
		return err
	})
	if err != nil && !locked {
		why := "the lock of " + addr.String() + " could not be taken: " + config.Clean(admin.RewordUnavailable(err.Error()))
		if errors.Is(err, admin.ErrNameLockHeld) {
			why = "another command holds the lock of " + addr.String()
		}
		return 0, cliframe.Failf("%s; the new credential is in use and the old one is not cancelled; run the same command again", why).
			WithHint(r.hint("renew")).WithWrap()
	}
	return acked, err
}

// revokeOldLocked is revokeOld under the lock l: the key is revoked at one second before the new iat, so a JWT issued
// at or before that is refused and the new one is not. ctx is the lock's. With no policy (push nil) it returns how many
// servers took the update; under one push is the engine's account write.
func (r *renewRun) revokeOldLocked(ctx context.Context, l admin.NameLock, res renewResult, push reissuePush) (int, error) {
	addr := r.addr
	again := r.hint("renew")
	// cut is true when the lock was lost while a step ran: that step may have reached servers, and the command that has the
	// lock now may have cancelled the old credential.
	cut := func() bool { return errors.Is(context.Cause(ctx), admin.ErrLockLost) }
	unread := func(err error) error {
		old := "the old one is not cancelled"
		switch {
		case errors.Is(err, admin.ErrLockLost): // the command that has the lock now may have cancelled it
			old = "this run did not cancel the old one"
		case cut():
			old, err = "this run could not confirm that the old one is cancelled", context.Cause(ctx)
		}
		return cliframe.Failf("%s uses the new credential, but %s: %s; run the same command again", addr, old, config.Clean(admin.RewordUnavailable(err.Error()))).
			WithHint(again).WithWrap()
	}
	cur, _, err := r.adm.UserOfLocked(ctx, l, addr)
	switch {
	case errors.Is(err, admin.ErrNoRecord):
		return 0, cliframe.Failf("%s was removed while this command ran, so nothing was cancelled", addr).WithWrap()
	case err != nil:
		return 0, unread(err)
	case cur != res.pub:
		return 0, cliframe.Failf("the key of %s changed while this command ran: the directory now names another key, so nothing was cancelled", addr).WithWrap()
	}
	rec, _, err := r.adm.IssuedByKey(ctx, res.pub)
	if err != nil {
		return 0, unread(err)
	}
	if rec.RevokedAt != "" {
		return 0, r.keyRevoked(ctx, cliframe.Failf("the issue record says the key of %s was revoked at %s, so this run cancelled nothing", addr, config.Clean(rec.RevokedAt)).WithWrap())
	}
	// A quick read is enough here, and the lock has no time to spare for a full one: RevokeUsers reads the full window
	// before it pushes and refuses on a later revocation in any copy. The engine's write does not, so it gets the full one.
	read := revReadQuick
	if push != nil {
		read = revReadFull
	}
	rev, err := keyRevokedAt(ctx, r.cfg, r.env, r.servers, res.pub, read)
	if err != nil {
		return 0, unread(err)
	}
	if rev.Any && rev.Latest.Unix() >= res.iat {
		return 0, r.keyRevoked(ctx, cliframe.Failf("a server holds a revocation of the key of %s dated %s, at or after the new credential, so this run cancelled nothing", addr, rev.Latest.UTC().Format(time.RFC3339)).WithWrap())
	}
	if push != nil { // the write puts back the record's revocation of the key when it is the later one
		held, err := policyRecordRevokes(ctx, r.cfg, r.env, r.adm, res.pub)
		if err != nil {
			return 0, unread(err)
		}
		if !held.IsZero() && held.Unix() >= res.iat {
			return 0, r.keyRevoked(ctx, cliframe.Failf("the record of the policy in force has a revocation of the key of %s dated %s, at or after the new credential, so this run cancelled nothing", addr, held.UTC().Format(time.RFC3339)).WithWrap())
		}
	}
	times, _, err := r.adm.IssuedHistoryByKey(ctx, res.pub)
	if err == nil && times.Max.After(time.Unix(res.iat, 0)) {
		return 0, cliframe.Failf("another run signed a newer credential for %s, dated %s, so this run cancelled nothing; run the same command again", addr, times.Max.UTC().Format(time.RFC3339)).
			WithHint(again).WithWrap()
	}
	at := time.Unix(res.iat-1, 0).UTC()
	// The issue record must hold no credential of the key dated after the new one (ADR 0115): checked at the new
	// credential's own time, since the record holds that credential too and the revocation time is one second before it.
	if _, err := ctl.CheckNotFutureIssued(ctx, r.adm, []ctl.RevokeTarget{{Name: addr.String(), Key: res.pub, Kept: true}}, time.Unix(res.iat, 0), r.stderr); err != nil {
		return 0, cliframe.Failf("%v", err).WithHint(again).WithWrap()
	}
	if err := l.Check(ctx); err != nil {
		return 0, unread(err)
	}
	if push != nil {
		// l.Check is the last step before the push: a lost lock pushes nothing.
		err := push(ctx, []string{res.pub}, at, l.Check)
		switch {
		case !policyRenewCancelled(err) && (errors.Is(err, admin.ErrLockLost) || err != nil && cut()):
			return 0, unread(err)
		case err != nil:
			return 0, policyRenewError(addr, err, operatorKeyFile(r.cfg, r.env), again)
		}
		return 0, nil
	}
	var out bytes.Buffer
	n, err := revokeUsersAt(ctx, r.cfg, r.env, r.servers, map[string]time.Time{res.pub: at}, &out, l.Check)
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(l, "warning: ") {
			fmt.Fprintln(r.stderr, l)
		}
	}
	var later *apply.LaterRevocationError
	if errors.As(err, &later) {
		// Running renew again cannot help: the server refuses the new credential too.
		return 0, r.keyRevoked(ctx, cliframe.Failf("%s uses the new credential, but a server holds a later revocation of its key, dated %s, so the new one is refused there; nothing was pushed", addr, later.Held.Format(time.RFC3339)).WithWrap())
	}
	// The check right before the push refused, or the lock was lost during it.
	if errors.Is(err, admin.ErrLockLost) || err != nil && cut() {
		return 0, unread(err)
	}
	if err != nil {
		return 0, cliframe.Failf("%s uses the new credential, but the old one was not cancelled on every server: %v; run the same command again", addr, config.Clean(err.Error())).
			WithHint(r.hint("renew")).WithWrap()
	}
	return n, nil
}

// confirmRevoked reads the revocation revokeOldLocked pushed back from the servers, and reports success only when every
// server's copy cancels the old credential and none refuses the new one. It holds no lock: a reissue or delete that got
// in since the push shows as a revocation at or after the new iat, which fails the run.
func (r *renewRun) confirmRevoked(res renewResult, acked int) (renewResult, error) {
	addr := r.addr
	again := r.hint("renew")
	ctx, cancel := context.WithTimeout(context.Background(), applyDeadline)
	defer cancel()
	// A server that holds a revocation of the key dated at or after the new credential's iat refuses that credential.
	// apply.RevokeUsers pushes nothing when it reads one, but one can get in after its reads. Read every copy to find out.
	rev, err := keyRevokedAt(ctx, r.cfg, r.env, r.servers, res.pub, revReadFull)
	if err != nil {
		return res, &renewUnfinished{cliframe.Failf("%s uses the new credential; the old one's cancellation was pushed but is not proven on every server: %v; run the same command again", addr, config.Clean(err.Error())).
			WithHint(again).WithWrap()}
	}
	if rev.Any && rev.Latest.Unix() >= res.iat {
		return res, r.keyRevoked(ctx, cliframe.Failf("%s uses the new credential, but a server holds a revocation of its key dated %s, at or after the new credential, so the new one is refused there", addr, rev.Latest.UTC().Format(time.RFC3339)).WithWrap())
	}
	// Every server's copy must revoke the old credential before the run says it no longer works.
	if !rev.All || rev.Earliest.Unix() < res.iat-1 {
		return res, cliframe.Failf("%s uses the new credential, but the old one may still work on a server: not every server holds its cancellation; run the same command again", addr).
			WithHint(again).WithWrap()
	}
	res.revokedAt, res.acked = time.Unix(res.iat-1, 0).UTC(), acked
	return res, nil
}
