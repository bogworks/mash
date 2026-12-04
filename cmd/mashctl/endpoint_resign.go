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
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/mint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

const endpointResignUsage = `Usage: mashctl endpoint resign <address> [--wait TIME] [--again] [--dry-run]
       [--json]
  address      the endpoint, as owner.group.name
  --wait TIME  how long to wait for the endpoint to use the new credential,
               for example 30s or 2m (default 60s)
  --again      sign a new credential even when one was sent and not yet used
  --dry-run    print what would change, and change nothing
  --json       print the result as JSON
  Gives the endpoint a new credential for the key it already has, by mail to
  its inbox. When the endpoint is seen using it, the old credential is
  cancelled on every server. If that does not happen in time, nothing is
  cancelled and the old credential keeps working; run the same command again
  to finish. An endpoint that is offline takes the credential when it next
  connects.
Example:
  mashctl endpoint resign acme.demo.bob
`

var endpointResignSpec = epSpec{
	name: "resign", usage: endpointResignUsage, flags: []string{"--dry-run", "--again"}, values: []string{"--wait"},
	min: 1, max: 1, need: "the endpoint address (owner.group.name)", check: checkResignArgs,
}

const (
	// defaultResignWait is how long resign waits for proof when --wait is not given; maxResignWait is the most it takes.
	defaultResignWait = 60 * time.Second
	maxResignWait     = time.Hour

	// resignTag marks an issue record entry as a credential of resign.
	resignTag = "resign"

	// The mail that carries the credential: Mash-Credential names the kind and its version, the body is the user JWT.
	resignCredentialHeader  = "Mash-Credential"
	resignCredentialVersion = "1"
	resignKindHeader        = "Mash-Kind"
	resignKindFYI           = "fyi"
)

var (
	// resignPoll is how long resign waits between two reads of the connections.
	resignPoll = 2 * time.Second
	// resignMaxFloorWait is the longest resign waits for the clock to pass the newest issue or revocation time of the
	// key. A time further ahead than that is a clock that is wrong somewhere, and is refused.
	resignMaxFloorWait = 10 * time.Second
	// resignSleep waits d, or until ctx ends; a test replaces it.
	resignSleep = func(ctx context.Context, d time.Duration) error {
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

// resignOpenProbe opens the system account connection and returns the probe that reads the connections over it; a test
// replaces it.
var resignOpenProbe = func(cfg config.Config, env func(string) string) (connProbe, func(), error) {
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

// checkResignArgs reads the address and --wait.
func checkResignArgs(in *epInput) error {
	if err := checkAddress(in); err != nil {
		return err
	}
	in.wait = defaultResignWait
	v, ok := in.values["--wait"]
	if !ok {
		return nil
	}
	bad := cliframe.Usagef("--wait needs a time such as 30s or 2m, at most 1h")
	d, err := time.ParseDuration(v)
	if n, nerr := strconv.Atoi(v); nerr == nil {
		d, err = time.Duration(n)*time.Second, nil // a bare number is seconds
	}
	if err != nil || d < 0 || d > maxResignWait {
		return bad
	}
	in.wait = d
	return nil
}

// resignResult is what one run of resign did.
type resignResult struct {
	planned   bool
	pending   bool // dry run: a credential was sent earlier and is waited for, not signed again
	pub       string
	iat       int64
	signed    bool // this run signed the credential
	delivered bool // the credential is in the endpoint's inbox (sent by this run or an earlier one)
	proved    bool
	revokedAt time.Time // zero when nothing was revoked
	acked     int
}

// resignJSON is the JSON of resign.
type resignJSON struct {
	Address   string  `json:"address"`
	Key       string  `json:"key"`
	IssuedAt  *int64  `json:"iat"`
	Signed    bool    `json:"signed"`
	Delivered bool    `json:"delivered"`
	Proved    bool    `json:"proved"`
	RevokedAt *string `json:"revoked_at"`
	DryRun    bool    `json:"dry_run"`
}

// resignDetailJSON is resign's JSON with --detail.
type resignDetailJSON struct {
	resignJSON
	ServersAcknowledged int `json:"servers_acknowledged"`
}

func (r resignResult) jsonOf(addr sap.Address) resignJSON {
	j := resignJSON{Address: addr.String(), Key: r.pub, Signed: r.signed, Delivered: r.delivered, Proved: r.proved, DryRun: r.planned}
	if r.iat != 0 {
		j.IssuedAt = &r.iat
	}
	if !r.revokedAt.IsZero() {
		s := r.revokedAt.UTC().Format(time.RFC3339)
		j.RevokedAt = &s
	}
	return j
}

// runEndpointResign is `mashctl endpoint resign` (ADR 0218).
func runEndpointResign(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	if helpAsked(args) {
		fmt.Fprint(stdout, endpointResignUsage)
		return 0
	}
	in, err := parseEpInput(endpointResignSpec, args)
	if err != nil {
		return cliframe.Report(stdout, stderr, err, jsonRequested(args, "--wait"))
	}
	in.detail = g.Detail
	res, err := epResign(&in, env, lookup, stderr)
	if err != nil {
		var np *resignNotProved
		if errors.As(err, &np) && in.json {
			// the facts are the answer; the exit code says the run is not finished
			printResign(stdout, in.addr, res, g.Detail, true)
			return 1
		}
		return cliframe.Report(stdout, stderr, err, in.json)
	}
	printResign(stdout, in.addr, res, g.Detail, in.json)
	return 0
}

// resignNotProved is the failure of a run that delivered the credential and did not see the endpoint use it in time.
type resignNotProved struct{ err *cliframe.Error }

func (e *resignNotProved) Error() string { return e.err.Error() }
func (e *resignNotProved) Unwrap() error { return e.err }

// printResign writes the result of a run in the form asked for.
func printResign(w io.Writer, addr sap.Address, res resignResult, detail, jsonOut bool) {
	if jsonOut {
		if detail && !res.planned {
			writeJSON(w, resignDetailJSON{resignJSON: res.jsonOf(addr), ServersAcknowledged: res.acked})
		} else {
			writeJSON(w, res.jsonOf(addr))
		}
		return
	}
	if res.planned {
		if res.pending {
			fmt.Fprintf(w, "Would finish re-signing %s: the credential sent is not yet in use\n", addr)
		} else {
			fmt.Fprintf(w, "Would re-sign the credential of %s\n", addr)
		}
		return
	}
	fmt.Fprintf(w, "Re-signed %s; the old credential no longer works\n", addr)
	if detail {
		fmt.Fprintln(w, cliframe.Block(
			cliframe.Row{Label: "key", Value: res.pub},
			cliframe.Row{Label: "issued", Value: time.Unix(res.iat, 0).UTC().Format(time.RFC3339)},
			cliframe.Row{Label: "old credential cancelled at", Value: res.revokedAt.UTC().Format(time.RFC3339)},
			cliframe.Row{Label: "servers acknowledged", Value: strconv.Itoa(res.acked)},
		))
	}
}

// resignRun is what one run of resign works with.
type resignRun struct {
	cfg     config.Config
	env     func(string) string
	servers int
	keys    *ctlkeys.Authority
	acct    string
	adm     *admin.Admin
	addr    sap.Address
	again   bool
	stderr  io.Writer
}

// ctx is a context for one step of the run. The deadline of the admin connection is for a short command; the wait for
// proof is longer, so each step has its own.
func (r *resignRun) ctx() (context.Context, context.CancelFunc) {
	d := r.cfg.AdminTimeout
	if d <= 0 {
		d = config.DefaultAdminTimeout
	}
	return context.WithTimeout(context.Background(), d)
}

// resignSeen is what the run read about the endpoint before it changes anything.
type resignSeen struct {
	pub        string
	floor      int64 // the credential is issued strictly after this Unix second
	pendingIat int64 // the iat of a credential sent earlier and not yet cancelled-for, or 0
	// pendingIssuer is the key that signed that credential, read from the mail the inbox holds; set with pendingIat.
	pendingIssuer string
}

// refuse is a refusal: nothing was changed.
func (r *resignRun) refuse(format string, a ...any) *cliframe.Error {
	return cliframe.Failf(format+"; nothing was changed", a...)
}

// look reads what the run needs and refuses what resign cannot do. It changes nothing.
func (r *resignRun) look(ctx context.Context) (resignSeen, error) {
	var s resignSeen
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
		return s, epErrOf(addr, "endpoint_missing", "")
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
		return s, r.refuse("%s is suspended and takes no mail", addr).WithHint("mashctl endpoint resume " + addr.String())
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
		return s, r.refuse("the key of %s was revoked", addr).WithHint("mashctl endpoint reissue " + addr.String())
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
	rev, err := keyRevokedAt(ctx, r.cfg, r.env, r.servers, pub)
	if err != nil {
		return s, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; nothing was changed")
	}
	s.floor = times.Max.Unix()
	// The floor is the latest revocation of any copy: a new credential must be issued after every revocation any
	// server holds.
	if rev.Any && rev.Latest.Unix() > s.floor {
		s.floor = rev.Latest.Unix()
	}
	// A credential sent by an earlier run and not yet used: the newest entry is a re-sign nothing newer follows, no
	// cancellation covers it yet, and the inbox still holds its mail.
	if iat, err := time.Parse(time.RFC3339, rec.IssuedAt); err == nil && !r.again && slicesHas(rec.Tags, resignTag) && iat.Equal(times.Max) {
		age := r.cfg.Limits.InboxMaxAge
		if age <= 0 {
			age = store.InboxMaxAge
		}
		// Covered only when every server's copy revokes the key at a time reaching the credential. After a partial
		// push the lagging servers still accept it, so the rerun finishes that push rather than signing anew.
		covered := rev.All && rev.Earliest.Unix() >= iat.Unix()-1
		if !covered && time.Since(iat) < age {
			s.pendingIat = iat.Unix()
		}
		// The mail may be gone (evicted, deleted), never sent (the record is written before the mail), or not the
		// credential the record names: then there is nothing to wait for, and the run signs again, as --again does.
		// The mail is read, not just found, because proof names the key that signed it.
		if s.pendingIat != 0 {
			id := "credential-" + pub + "-" + strconv.FormatInt(s.pendingIat, 10)
			body, held, err := r.adm.MailByID(ctx, addr, resignCredentialHeader, id, iat)
			if err != nil {
				return s, epErrOf(addr, "server", admin.RewordUnavailable(err.Error()))
			}
			if held {
				s.pendingIssuer = r.pendingIssuerOf(body, pub, s.pendingIat)
			}
			if s.pendingIssuer == "" {
				s.pendingIat = 0
			}
		}
	}
	// Room for another issue entry is needed only by a run that signs. A pending run signs nothing: it waits for the
	// credential already sent and cancels the old one, so a full history does not stop it. Truncated also means the
	// newest time may not cover every credential; for a pending run the pending entry is the newest, so that holds. A
	// covered history (a retained entry carries max_issued_at) has no such limit: the newest entry holds the key's
	// newest issue time however many older ones were dropped.
	if s.pendingIat == 0 && !times.Covered && (times.Truncated || (times.Limit > 0 && times.Revisions+1 >= times.Limit)) {
		return s, r.refuse("the issue record of %s is full: it keeps %d entries of one key and a new one would drop the oldest; a reissue gives the endpoint a new key", addr, times.Limit).WithHint("mashctl endpoint reissue " + addr.String())
	}
	return s, nil
}

// pendingIssuerOf is the issuer of the credential in body when it is the credential of the key pub issued at iat for
// the account of this run, and "" when it is anything else. DecodeUserClaims verifies the signature against the claimed
// issuer. The account is judged as the receiver does (internal/credswap): the account is the issuer_account when the
// JWT names one, else the issuer, and the issuer must be an account key.
func (r *resignRun) pendingIssuerOf(body []byte, pub string, iat int64) string {
	uc, err := jwt.DecodeUserClaims(strings.TrimSpace(string(body)))
	if err != nil || uc.Subject != pub || uc.IssuedAt != iat || !nkeys.IsValidPublicAccountKey(uc.Issuer) {
		return ""
	}
	acct := uc.IssuerAccount
	if acct == "" {
		acct = uc.Issuer
	}
	if acct != r.acct {
		return ""
	}
	return uc.Issuer
}

func slicesHas(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// epResign re-signs the credential of the endpoint and, once it is seen in use, cancels the old one.
func epResign(in *epInput, env func(string) string, lookup config.Lookup, stderr io.Writer) (resignResult, error) {
	addr := in.addr
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return resignResult{}, failErr(err)
	}
	keys, acct, err := epAccountOf(cfg, env)
	if err != nil {
		return resignResult{}, epErrOf(addr, "no_account_key", err.Error())
	}
	announceTarget(cfg, env, stderr, in.detail)
	adm, _, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg)
	if err != nil {
		return resignResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; nothing was changed")
	}
	defer closeAdmin()
	r := &resignRun{cfg: cfg, env: env, servers: serverCount(cfg), keys: keys, acct: acct, adm: adm, addr: addr,
		again: in.flags["--again"], stderr: stderr}

	ctx, cancel := r.ctx()
	seen, err := r.look(ctx)
	cancel()
	if err != nil {
		return resignResult{}, err
	}
	if in.flags["--dry-run"] {
		return resignResult{planned: true, pending: seen.pendingIat != 0, pub: seen.pub}, nil
	}
	// Proof is read from the connections of the account, so the system account credentials are needed: say so before
	// anything is signed.
	probe, closeProbe, err := resignOpenProbe(cfg, env)
	if err != nil {
		return resignResult{}, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; nothing was changed")
	}
	defer closeProbe()

	// One re-sign of an endpoint at a time on this host; the same lock as reissue takes. It is held while the credential
	// is signed and sent, and released before the wait for proof: the endpoint takes the same lock to swap its creds
	// file (internal/credswap) and gives up after 10 s, and when mashctl and the endpoint share a config directory a
	// lock held through the wait would keep the endpoint from ever taking the new credential. A reissue during the wait
	// is caught by revokeOld, which checks the key did not change.
	unlock := func() {}
	if lockPath, lerr := credsFileFor(cfg, addr); lerr == nil {
		lockPath += ".lock"
		if err := epPrepDir(parentDir(lockPath)); err != nil {
			return resignResult{}, cliframe.Failf("the directory for the lock is not usable: %v; nothing was changed", err)
		}
		u, lerr := epLock(lockPath)
		switch {
		case errors.Is(lerr, errEpBusy) || errors.Is(lerr, errEpOldLock):
			return resignResult{}, r.refuse("another reissue or re-sign of %s holds the lock; run this again later", addr)
		case lerr != nil:
			return resignResult{}, cliframe.Failf("cannot take the lock %s: %v; nothing was changed", lockPath, lerr)
		}
		unlock = u
	}

	res := resignResult{pub: seen.pub}
	var uc *jwt.UserClaims
	if seen.pendingIat == 0 {
		uc, err = r.signAndSend()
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
	issuer := r.issuer(uc, seen)

	res.proved = r.waitProof(probe, seen.pub, issuer, res.iat, in.wait)
	if !res.proved {
		return res, &resignNotProved{cliframe.Failf("%s has not been seen using the new credential in time: nothing was cancelled and the old credential still works; if the endpoint is offline it takes the new one when it next connects; if it cannot connect with the new one, mashctl endpoint reissue and a join file recover it", addr).
			WithHint("mashctl endpoint resign " + addr.String()).WithWrap()}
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

// issuer is the key that signed the credential this run waits for: the one it signed, or on a pending rerun the one
// that signed the mail the inbox holds (look read it). Proof names it, so a JWT of the same key and iat from another
// signer is not proof.
func (r *resignRun) issuer(uc *jwt.UserClaims, seen resignSeen) string {
	if uc != nil {
		return uc.Issuer
	}
	return seen.pendingIssuer
}

// signAndSend signs the new credential under the name's lock, records it, and mails it to the endpoint. The record is
// written before the mail is sent.
func (r *resignRun) signAndSend() (*jwt.UserClaims, error) {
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
		if seen.pendingIat != 0 {
			return r.refuse("another run of resign sent a credential to %s while this one started; run this again", addr)
		}
		if uc, tok, err = r.sign(seen); err != nil {
			return err
		}
		rec := store.Issued{PublicKey: seen.pub, Address: addr.Flat(), Owner: addr.Owner, Kind: store.IssuedEndpoint,
			Tags: []string{resignTag}, Purpose: store.PurposeIssue, IssuedAt: time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339)}
		if err := r.adm.RecordIssuedChecked(ctx, rec); err != nil {
			switch {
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
		hdr.Set(resignCredentialHeader, resignCredentialVersion)
		hdr.Set(resignKindHeader, resignKindFYI)
		hdr.Set(jetstream.MsgIDHeader, "credential-"+seen.pub+"-"+strconv.FormatInt(uc.IssuedAt, 10))
		if _, err := r.adm.PublishMail(ctx, addr, hdr, []byte(tok)); err != nil {
			// Not sent: take the re-sign mark off the entry (same time, so the newest time is the same), so a rerun
			// signs again and does not wait for a credential that never left.
			rec.Tags = []string{}
			if werr := r.adm.RecordIssuedChecked(ctx, rec); werr != nil {
				fmt.Fprintf(r.stderr, "warning: the entry for the credential was not marked as unsent (%v); run again with --again\n", werr)
			}
			if errors.Is(err, admin.ErrInboxTakesNoMail) {
				return r.refuse("the inbox of %s takes no mail now", addr)
			}
			return epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; the credential was not sent")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return uc, nil
}

// sign signs the credential for the endpoint's key, with the key that signs it today and the permissions of its
// address. Its iat is strictly later than every issue time of the key in the record and every revocation of it in the
// account: the run waits for the clock to pass that time, then reads the iat back from the token.
func (r *resignRun) sign(seen resignSeen) (*jwt.UserClaims, string, error) {
	now := time.Now().Unix()
	if seen.floor-now > int64(resignMaxFloorWait/time.Second) {
		return nil, "", r.refuse("the newest credential or cancellation of the key of %s is dated %s, in the future: fix the clock of the machine that made it", r.addr,
			time.Unix(seen.floor, 0).UTC().Format(time.RFC3339))
	}
	for try := 0; try < 3; try++ {
		if wait := time.Until(time.Unix(seen.floor+1, 0)); wait > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), wait+time.Second)
			err := resignSleep(ctx, wait)
			cancel()
			if err != nil {
				return nil, "", err
			}
		}
		tok, acct, err := mint.SignUser(r.keys, r.addr, seen.pub)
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
	return nil, "", r.refuse("the credential for %s was not issued after the newest issue or cancellation time of its key: check this machine's clock", r.addr)
}

// waitProof reads the connections until the endpoint is seen using the credential (key, issuer and iat match) or wait
// has passed. It reads at least once. A read that fails counts as not seen.
func (r *resignRun) waitProof(probe connProbe, pub, issuer string, iat int64, wait time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), wait+applyDeadline)
	defer cancel()
	end := time.Now().Add(wait)
	for {
		if sc, err := probe(ctx); err == nil && connectedWith(sc, pub, issuer, iat) {
			return true
		}
		left := time.Until(end)
		if left <= 0 {
			return false
		}
		if resignSleep(ctx, min(resignPoll, left)) != nil {
			return false
		}
	}
}

// connectedWith reports whether some server shows a connection of the key pub whose JWT was signed by issuer and issued
// at iat. An empty issuer means any issuer; resign always names one. The key alone is not proof: the old
// credential has the same key.
func connectedWith(sc connScan, pub, issuer string, iat int64) bool {
	for _, s := range sc.Conns {
		for _, c := range s.Conns {
			if c.Key == pub && (issuer == "" || c.IssuerKey == issuer) && c.IssuedAt == iat {
				return true
			}
		}
	}
	return false
}

// revokeOld cancels the old credential once the new one is proved: the key is revoked at one second before the new
// iat, so a JWT issued at or before that is refused and the new one is not.
func (r *resignRun) revokeOld(res resignResult) (resignResult, error) {
	addr := r.addr
	ctx, cancel := r.ctx()
	defer cancel()
	cur, _, err := r.adm.UserOf(ctx, addr)
	if err != nil {
		return res, epErrOf(addr, "server", admin.RewordUnavailable(err.Error())+"; the new credential is in use and the old one is not cancelled")
	}
	if cur != res.pub {
		return res, cliframe.Failf("the key of %s changed while this command ran, so nothing was cancelled", addr)
	}
	at := time.Unix(res.iat-1, 0).UTC()
	// The issue record must hold no credential of the key dated after the new one (ADR 0115): checked at the new
	// credential's own time, since the record holds that credential too and the revocation time is one second before it.
	if err := ctl.CheckNotFutureIssued(ctx, r.adm, []ctl.RevokeTarget{{Name: addr.String(), Key: res.pub}}, time.Unix(res.iat, 0), r.stderr); err != nil {
		return res, cliframe.Failf("%v", err).WithHint("mashctl endpoint resign " + addr.String()).WithWrap()
	}
	var out bytes.Buffer
	n, err := revokeUsersAt(ctx, r.cfg, r.env, r.servers, map[string]time.Time{res.pub: at}, &out)
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(l, "warning: ") {
			fmt.Fprintln(r.stderr, l)
		}
	}
	if err != nil {
		return res, cliframe.Failf("%s uses the new credential, but the old one was not cancelled on every server: %v; run the same command again", addr, config.Clean(err.Error())).
			WithHint("mashctl endpoint resign " + addr.String()).WithWrap()
	}
	// apply.RevokeUsers never lowers a cutoff, so a server that already holds a revocation of the key dated at or after
	// the new credential's iat keeps it, and refuses the new credential. Read the revocation back to find out.
	rev, err := keyRevokedAt(ctx, r.cfg, r.env, r.servers, res.pub)
	if err != nil {
		return res, cliframe.Failf("%s uses the new credential, but whether the old one is cancelled cannot be confirmed: %v; run the same command again", addr, config.Clean(err.Error())).
			WithHint("mashctl endpoint resign " + addr.String()).WithWrap()
	}
	if rev.Any && rev.Latest.Unix() >= res.iat {
		return res, cliframe.Failf("%s uses the new credential, but a server holds a revocation of its key dated %s, at or after the new credential, so the new one is refused there", addr, rev.Latest.UTC().Format(time.RFC3339)).
			WithHint("mashctl endpoint resign " + addr.String() + " --again").WithWrap()
	}
	res.revokedAt, res.acked = at, n
	return res, nil
}
