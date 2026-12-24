// Package ctl is the admin verb set of mashctl.
package ctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/natsauth"
	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	madmin "github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// NotRevoked is the line printed when a command stopped before it revoked anything.
const NotRevoked = "nothing was revoked; the key is still valid"

// ShortKey is the first 8 characters of a key for messages, or all of it when it is shorter: a user key read from a
// directory record may be short or malformed, and slicing it must never panic.
func ShortKey(k string) string { return config.Clean(fmt.Sprintf("%.8s", k)) }

// usageWidth is the widest line of the help: eighty columns.
const usageWidth = 80

// Usage is the full verb listing for prog. Each command takes a line, wrapped with a hanging indent when it is long,
// and its description follows indented under it, wrapped; no line passes eighty columns.
func Usage(prog string) string { return usage(prog, "", "") }

// TopHelp is the help of the tool itself, `mashctl --help`: Usage with intro (the sentence that says what SAP, NATS
// and creds are) after the usage line and tail (the global options) after the verbs. Either may be empty.
func TopHelp(prog, intro, tail string) string { return usage(prog, intro, tail) }

func usage(prog, intro, tail string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Usage: %s <verb> [args]\n\n", prog)
	if intro != "" {
		b.WriteString(intro + "\n\n")
	}
	line := func(left, right string) {
		for _, l := range wrapUsageLeft("  "+prog+" "+left, "          ") {
			b.WriteString(l + "\n")
		}
		if right != "" {
			for _, l := range wrapWords("      "+right, "      ") {
				b.WriteString(l + "\n")
			}
		}
	}
	line("init --config path [--dry-run] [--json]", "set mash up on a NATS server you already have, from a setup file; safe to run again")
	line("status [--json]", "one line per server: whether it works, how many endpoints it has, how many are online")
	line("limits show [--json]", "print the limits in force")
	line("doctor [--strict] [--json]", "check the server, mash's storage on it and every endpoint's records, and say how to fix what is wrong; changes nothing")
	line("limits apply [prefix] [--dry-run] [--json]", "raise existing inboxes to the configured limits (never lowers); prefix is an owner, owner.group or one address")
	if prog == "mashctl" {
		endpointLines(line)
		line("version [--json]", "print the version and the commit")
	}
	if tail != "" {
		b.WriteString("\n" + tail + "\n")
	}
	return b.String()
}

// wrapUsageLeft breaks a command line before a word or a [bracketed option] so that no line passes usageWidth; a
// continuation starts with indent. A bracketed option is never split.
func wrapUsageLeft(s, indent string) []string {
	var toks []string
	for i := 0; i < len(s); {
		if s[i] == ' ' {
			i++
			continue
		}
		j := i
		if s[i] == '[' {
			if k := strings.IndexByte(s[i:], ']'); k >= 0 {
				j = i + k + 1
			}
		}
		for j < len(s) && s[j] != ' ' {
			j++
		}
		toks = append(toks, s[i:j])
		i = j
	}
	return wrapTokens(toks, "  ", indent)
}

// wrapWords breaks text (which starts with its first line's indent) at spaces so that no line passes usageWidth.
func wrapWords(s, indent string) []string {
	return wrapTokens(strings.Fields(s), indent, indent)
}

func wrapTokens(toks []string, first, indent string) []string {
	var lines []string
	cur := first
	empty := true
	for _, t := range toks {
		if !empty && len([]rune(cur))+1+len([]rune(t)) > usageWidth {
			lines = append(lines, cur)
			cur, empty = indent, true
		}
		if !empty {
			cur += " "
		}
		cur += t
		empty = false
	}
	return append(lines, cur)
}

func endpointLines(line func(left, right string)) {
	line("endpoint list [prefix] [--wide] [--json]", "the endpoints in the directory")
	line("endpoint show <address> [--json]", "one endpoint: its state, labels and public key")
	line("endpoint create <address> [--out PATH] [--public-key PATH] [--dry-run] [--json]", "make an endpoint and its credentials, for example acme.demo.bob")
	line("endpoint reissue <address> [--out PATH] [--public-key PATH] [--dry-run] [--json]", "give an endpoint new credentials and cancel the old ones")
	line("endpoint renew <address> [--wait TIME] [--again] [--dry-run] [--json]", "new credential for the key an endpoint has")
	line("endpoint delete <address> [--yes] [--dry-run] [--json]", "revoke the endpoint's user key, remove its record and inbox, burn the address, rename its creds file")
	line("endpoint set <address> key=value... [--dry-run] [--json]", "set role, description, host, capability or label.NAME")
	line("endpoint unset <address> key... [--dry-run] [--json]", "remove those values")
	line("endpoint suspend <address> [--json]", "refuse new mail to an endpoint; its stored mail and credentials stay")
	line("endpoint resume <address> [--json]", "take new mail again, undoing suspend")
	line("endpoint inbox <address> [--after number] [--limit n] [--json]", "what is in an endpoint's inbox, without any message text")
	line("endpoint permissions <address> [--json]", "the NATS permissions an endpoint's user needs")
}

// OpenAdmin connects to the server with the admin credentials and returns the admin handle, a context carrying the
// command's deadline (admin_timeout, else 30 seconds) and a func that releases both. prog is the command prefix of
// error text. env names the key folder (ctlkeys.DirFor), whose account key signs directory records. The caller must call
// the func when done.
func OpenAdmin(prog string, cfg config.Config, env func(string) string) (*madmin.Admin, context.Context, func(), error) {
	return OpenAdminWith(prog, cfg, env)
}

// NoAdminCredsError is the refusal to open the admin connection because no admin credentials are configured. Nothing
// was tried: it is a configuration problem, not a state of the server.
type NoAdminCredsError struct{ Prefix string }

func (e *NoAdminCredsError) Error() string {
	return e.Prefix + ": no admin credentials: set MASH_ADMIN_CREDS, or \"admin_creds\" in config.json"
}

// ConnectError is a failure of the NATS client to connect: its text may quote the server address. Every other error of
// OpenAdminWith is mash's own or a local file's. Local is set when a TLS file that cannot be loaded is the cause.
type ConnectError struct {
	Local error
	err   error
}

func (e *ConnectError) Error() string { return e.err.Error() }

func (e *ConnectError) Unwrap() error { return e.err }

// OpenAdminWith is OpenAdmin with extra connection options, applied after the standard ones.
func OpenAdminWith(prog string, cfg config.Config, env func(string) string, extra ...nats.Option) (*madmin.Admin, context.Context, func(), error) {
	pfx, _, _ := strings.Cut(prog, " ")
	if cfg.Limits == (store.Limits{}) { // a Config not made by Load
		cfg.Limits = store.DefaultLimits()
	}
	if cfg.Owner == "" {
		return nil, nil, nil, errors.New(pfx + ": no owner: set \"owner\" in config.json, or MASH_ENDPOINT or --endpoint (its owner part is the owner these commands act for)")
	}
	if cfg.URL == "" {
		return nil, nil, nil, errors.New(pfx + ": no server is configured: set MASH_SERVER, or \"servers\" in config.json")
	}
	if cfg.AdminCreds == "" {
		return nil, nil, nil, &NoAdminCredsError{Prefix: pfx}
	}
	raw, err := config.ReadCredsFile(cfg.AdminCreds)
	if err != nil {
		var pe *fs.PathError
		if !errors.As(err, &pe) {
			return nil, nil, nil, err // a refusal of the file's type, mode or owner, in its own words
		}
		return nil, nil, nil, &UnreadableCredsError{Path: config.Clean(pe.Path), Err: err}
	}
	key, err := accountKey(pfx, cfg, env, raw)
	if err != nil {
		return nil, nil, nil, err
	}
	tlsReq, _, err := natsauth.RequireTLS(cfg.URL, cfg.SkipEncryption)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s: %w", pfx, err)
	}
	nc, err := natsauth.Connect(cfg.URL, append(append(append(natsauth.TLSOptions(cfg.TLSCA, cfg.TLSCert, cfg.TLSKey), tlsReq...), natsauth.UserCredentials(cfg.AdminCreds), nats.Name(prog), storedmsg.PrivateInboxes("_INBOX")), extra...)...)
	if err != nil {
		if se := natsauth.SilentServer(err, config.ShownURL(cfg.URL)); se != nil {
			return nil, nil, nil, se
		}
		if re := natsauth.RefusedServer(err); re != nil {
			return nil, nil, nil, re
		}
		return nil, nil, nil, &ConnectError{Local: natsauth.CheckTLSFiles(cfg.TLSCA, cfg.TLSCert, cfg.TLSKey),
			err: fmt.Errorf(pfx+": connect %s: %w", config.ShownURL(cfg.URL), config.RedactErr(natsauth.NoServersHint(natsauth.TLSHint(err)), cfg.URL))}
	}
	a, err := madmin.New(nc, cfg.Owner, key)
	if err != nil {
		nc.Close()
		return nil, nil, nil, err
	}
	a = a.WithNameRule(cfg.NameRule)
	if err := a.SetLimits(cfg.Limits); err != nil {
		nc.Close()
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), adminDeadline(cfg))
	return a, ctx, func() { cancel(); nc.Close() }, nil
}

// UnreadableCredsError is an admin creds file that cannot be opened (missing, or no permission). Its text names the
// file and nothing the operating system said, as `mashctl init` words an unreadable file.
type UnreadableCredsError struct {
	Path string
	Err  error // the operating system's error; never shown
}

func (e *UnreadableCredsError) Error() string { return "cannot read " + e.Path }
func (e *UnreadableCredsError) Unwrap() error { return e.Err }

// accountKey is the key that checks and signs directory records. Its public half is the account the admin credentials raw
// name; the key folder's account key signs, and must be the same account's. A folder without a usable account key is the
// error of a write only: the commands that read need no key.
func accountKey(pfx string, cfg config.Config, env func(string) string, raw []byte) (madmin.AccountKey, error) {
	id, err := sap.IdentityFromCredsAt(cfg.AdminCreds, raw)
	if err != nil {
		return madmin.AccountKey{}, err
	}
	open := func() (nkeys.KeyPair, error) {
		dir, err := ctlkeys.DirFor(cfg, env)
		if err != nil {
			return nil, err
		}
		ks, err := ctlkeys.Open(dir, cfg.SigningKeyPub)
		if err != nil {
			return nil, err
		}
		kp, _, err := ks.Account()
		return kp, err
	}
	if kp, err := open(); err == nil {
		pub, err := kp.PublicKey()
		kp.Wipe()
		if err != nil {
			return madmin.AccountKey{}, err
		}
		if pub != id.Account {
			return madmin.AccountKey{}, fmt.Errorf("%s: the admin credentials are for account %s, but the key folder holds the key of account %s; nothing was changed", pfx, id.Account, pub)
		}
	}
	return madmin.AccountKey{Public: id.Account, Open: open}, nil
}

// adminDeadline is the total deadline of one admin command: admin_timeout, else 30 seconds.
func adminDeadline(cfg config.Config) time.Duration {
	if cfg.AdminTimeout > 0 {
		return cfg.AdminTimeout
	}
	return config.DefaultAdminTimeout
}

// RecordAdminCreds puts the admin user held in the creds bytes raw in the issue record (kind admin, purpose issue), over
// a's connection. `mashctl init` uses it for the configured admin creds. Only the public key and the JWT's name, tags and issue time are read.
func RecordAdminCreds(ctx context.Context, a *madmin.Admin, owner string, raw []byte) error {
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return errors.New("mash: admin credentials hold no readable JWT")
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return errors.New("mash: admin credentials hold no readable user JWT")
	}
	issued := time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339)
	if uc.IssuedAt == 0 {
		issued = ""
	}
	return a.RecordIssued(ctx, store.Issued{PublicKey: uc.Subject, Address: uc.Name, Owner: owner, Kind: store.IssuedAdmin,
		Tags: []string(uc.Tags), IssuedAt: issued, Purpose: store.PurposeIssue})
}

// IssuedMarkRevoked is the write MarkRevoked makes; a test replaces it to make the write fail.
var IssuedMarkRevoked = func(ctx context.Context, a *madmin.Admin, user string, at time.Time) error {
	return a.MarkRevoked(ctx, user, at)
}

// MarkRevoked notes in the issue record that user's key was revoked at at. It runs after the revocation succeeded and
// is best effort: a key mash never recorded is no finding, any other failure is a warning on stderr, and nothing
// here fails or undoes the revocation.
func MarkRevoked(ctx context.Context, a *madmin.Admin, user string, at time.Time, stderr io.Writer) {
	err := IssuedMarkRevoked(ctx, a, user, at)
	if err == nil || errors.Is(err, madmin.ErrNotRecorded) {
		return
	}
	fmt.Fprintln(stderr, cliframe.Fold(fmt.Sprintf("warning: user key %s is revoked, but the issue record was not updated with it: %v", config.Clean(user), err)))
}

// RevokeTarget is a user key about to be revoked and the name to show for it in messages ("" shows the short key).
type RevokeTarget struct {
	Name, Key string
	Kept      bool // the endpoint keeps the key, so it can't be cancelled for every issue time
}

// HistoryCutError is CheckNotFutureIssued's refusal of a key whose oldest issue times may be gone. Max is the latest it
// has.
type HistoryCutError struct {
	who string
	Max time.Time
}

func (e *HistoryCutError) Error() string {
	return fmt.Sprintf("%s: the key has been re-recorded %d times or more; its oldest issue times are no longer kept; cannot show that no earlier credential is dated in the future; run again once this machine's clock is known to be right and the revocation time is well past the newest recorded issue time (%s), or fix the clock; nothing was changed", e.who, store.IssuedHistory, e.Max.Format(time.RFC3339))
}

// RevokedForAll is the time of a revocation that covers every credential of a key, whatever issue time it has. It is one
// fixed time, so that a second run finds the key revoked.
var RevokedForAll = time.Date(2126, 1, 1, 0, 0, 0, 0, time.UTC)

// CheckNotFutureIssued gives the time to revoke each key at, when the keys are given up for good: at, or RevokedForAll
// for a key whose signed issue times unsigned entries may have pushed out of the issue record.
//
// It refuses a revocation at time at when the issue record shows a user's JWT issued after at: NATS
// honours a revocation only for JWTs issued at or before it, so that JWT would stay valid. It looks at every issue
// time the record retains of the key, not only the latest: a reissue that keeps the key writes a new revision with a
// new time, and after a clock rollback the newer revision can be the earlier time while an older, future-dated JWT is
// still held. A key whose history is at the bucket's cap (store.IssuedHistory) may have lost its oldest revisions, so
// unless it is covered (a retained revision carries max_issued_at, madmin.IssuedTimes.Covered) it is
// refused unless a retained revision is already future-dated (the usual refusal). Every target is checked before
// the caller writes anything, and one refused key refuses them all; nothing has been changed when it returns an
// error. A key whose retained history cannot be shown to be complete from the bucket's marker
// (store.IssuedMarkerKey, madmin.IncompleteHistoryError) is refused too, with the way forward: revoke it by hand. A key with no record at all (the bucket or the key is absent: an older deployment, a key mash did not issue)
// gets one warning line on stderr and the revocation goes on. A record that exists but cannot be read, or whose
// issued_at is missing or not a time in any retained revision, cannot be ruled out and refuses the whole command. Only
// records the administrator signed count: an endpoint that has others stored under its key does not stop its own removal.
func CheckNotFutureIssued(ctx context.Context, a *madmin.Admin, targets []RevokeTarget, at time.Time, stderr io.Writer) (map[string]time.Time, error) {
	times := make(map[string]time.Time, len(targets))
	for _, t := range targets {
		var err error
		if times[t.Key], err = revokeTime(ctx, a, t, at, stderr); err != nil {
			return nil, err
		}
	}
	return times, nil
}

// revokeTime is CheckNotFutureIssued for one key.
func revokeTime(ctx context.Context, a *madmin.Admin, t RevokeTarget, at time.Time, stderr io.Writer) (time.Time, error) {
	times, found, err := a.IssuedHistoryByKey(ctx, t.Key)
	var bad *madmin.MalformedIssuedAtError
	if errors.As(err, &bad) {
		return at, fmt.Errorf("user key %s: its issue record has a missing or malformed issued_at (%q) in revision %d, so a future-dated credential cannot be ruled out; restore the record with `mashctl endpoint reissue <address> --out FILE --public-key FILE`, giving the endpoint's current public key file (the same key is recorded again) and run again; nothing was changed", config.Clean(t.Key), bad.Value, bad.Revision)
	}
	var incomplete *madmin.IncompleteHistoryError
	if errors.As(err, &incomplete) {
		return at, fmt.Errorf("user key %s: a future-dated credential cannot be ruled out: its issued history cannot be shown to be complete (%d revisions are kept and the record may have dropped older ones before its history limit was raised); revoke the key by hand in the account JWT, only after checking where it was issued; nothing was changed", config.Clean(t.Key), incomplete.Retained)
	}
	if err != nil {
		return at, fmt.Errorf("user key %s: its issue record could not be read (%v), so a future-dated credential cannot be ruled out; retry, and if the record is damaged restore it with `mashctl endpoint reissue <address>` (the same key is recorded again); nothing was changed", config.Clean(t.Key), err)
	}
	if times.PushedOut && !times.Covered && !t.Kept {
		return RevokedForAll, nil
	}
	if !found {
		fmt.Fprintln(stderr, cliframe.Fold(fmt.Sprintf("warning: user key %s has no issue record, so a future-dated credential cannot be ruled out; revoking anyway", config.Clean(t.Key))))
		return at, nil
	}
	if times.PushedOut && !times.Covered {
		fmt.Fprintln(stderr, cliframe.Fold(fmt.Sprintf("warning: the issue record of user key %s is full of entries the administrator did not sign, so an older record may be gone and a future-dated credential cannot be ruled out; revoking anyway", config.Clean(t.Key))))
	}
	who := t.Name
	if who == "" {
		who = config.Clean(t.Key)
	}
	if times.Max.After(at) {
		if times.Max.Equal(times.Latest) {
			return at, fmt.Errorf("%s's current creds JWT claims it was issued in the future (%s): the revocation would not cover it; fix this machine's clock (or the machine that minted it) and run again; nothing was changed", who, times.Max.Format(time.RFC3339))
		}
		return at, fmt.Errorf("%s: an earlier credential of this key was dated in the future (%s): the revocation would not cover it; wait until the revocation time is past that time, or fix this machine's clock (or the machine that minted it), and run again; nothing was changed", who, times.Max.Format(time.RFC3339))
	}
	if times.Truncated && !times.Covered {
		return at, &HistoryCutError{who: who, Max: times.Max}
	}
	return at, nil
}
