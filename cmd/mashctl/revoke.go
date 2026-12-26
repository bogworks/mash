package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
)

// revokeUsers revokes user keys in the account JWT and returns how many servers took the update; a test replaces it.
var revokeUsers = revokeUserKeys

// accountResolver is the resolver over a system account connection; a test replaces it.
var accountResolver = func(nc *nats.Conn, servers int) apply.Resolver {
	return apply.NATS{Conn: nc, Inventory: servers, ReadWait: readWait}
}

// revokeUserKeys opens the key store (the operator and account keys), connects with the system account credentials and
// revokes each user key with apply.RevokeUsers, printing one line per key. It never prints a seed. A non-nil at gives
// the revocation time of each key; nil means the current time. These keys are given up, so one that a server revokes later
// already is left as it is; revokeUsersAt refuses there. check, when not nil, runs right before the push
// (apply.RevokeParams.Check).
func revokeUserKeys(ctx context.Context, cfg config.Config, env func(string) string, servers int, users []string, stdout io.Writer, at func(user string) time.Time, check func(context.Context) error) (int, error) {
	var now func() time.Time
	all := map[string]time.Time{}
	if at != nil {
		for _, u := range users {
			if t := at(u); t.Equal(ctl.RevokedForAll) {
				all[u] = t
			} else {
				now = func() time.Time { return t } // the same for every other key
			}
		}
	}
	return revokeKeysAt(ctx, cfg, env, servers, users, all, stdout, now, check)
}

// revokeUsersAt revokes user keys, each at its own time (at, by public key); a test replaces it.
var revokeUsersAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, at map[string]time.Time, stdout io.Writer, check func(context.Context) error) (int, error) {
	users := make([]string, 0, len(at))
	for u := range at {
		users = append(users, u)
	}
	return revokeKeysAt(ctx, cfg, env, servers, users, at, stdout, nil, check)
}

// revokeKeysAt is revokeUserKeys with a revocation time per key (apply.RevokeParams.At); a key not in at is revoked at
// now.
func revokeKeysAt(ctx context.Context, cfg config.Config, env func(string) string, servers int, users []string, at map[string]time.Time, stdout io.Writer, now func() time.Time, check func(context.Context) error) (int, error) {
	keyDir, err := ctlkeys.DirFor(cfg, env)
	if err != nil {
		return 0, err
	}
	ks, err := ctlkeys.Open(keyDir, cfg.SigningKeyPub)
	if err != nil {
		return 0, err
	}
	if _, err := sysCredsPath("", env, cfg); err != nil {
		return 0, err
	}
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return 0, err
	}
	defer nc.Close()
	ctx, cancel := context.WithTimeout(ctx, applyDeadline)
	defer cancel()
	res, err := apply.RevokeUsers(ctx, apply.RevokeParams{Keys: ks, Resolver: accountResolver(nc, servers), Servers: servers, Now: now, At: at, Check: check}, users)
	if err != nil {
		return 0, err
	}
	if res.Warning != "" {
		fmt.Fprintln(stdout, cliframe.Fold("warning: "+res.Warning))
	}
	for _, u := range res.Revoked {
		fmt.Fprintf(stdout, "revoked user key %s...: %d server(s) acknowledged\n", ctl.ShortKey(u), res.Acked)
	}
	for _, u := range res.Already {
		fmt.Fprintf(stdout, "user key %s...: already revoked\n", ctl.ShortKey(u))
	}
	// Which servers were proved by the record they apply and which by their stored record (no user of the account has
	// connected to them, so they have no applied record to show).
	if ps, ok := stdout.(proofSink); ok {
		ps.SetProof(revokeProof{Applied: res.ByApplied, Stored: res.ByStored})
	}
	for _, l := range (apply.WriteProof{ByApplied: res.ByApplied, ByStored: res.ByStored}).ProvedLines() {
		fmt.Fprintln(stdout, l)
	}
	return res.Acked, nil
}

// revokeProof is the servers a revocation was proved on, by the record they apply and by their stored record.
type revokeProof struct {
	Applied, Stored []string
}

// proofSink is a writer that also takes the structured proof; revokeUserKeys hands it the server names as they are, so
// a name with a comma in it is never split.
type proofSink interface{ SetProof(revokeProof) }

// proofBuffer collects what revokeUsers writes and the proof it reports.
type proofBuffer struct {
	bytes.Buffer
	proof revokeProof
}

// SetProof records the proof.
func (b *proofBuffer) SetProof(p revokeProof) { b.proof = p }

// cleanList is the server names, each cleaned of control characters, joined with ", ". The JSON keeps the names raw.
func cleanList(names []string) string {
	c := make([]string, len(names))
	for i, n := range names {
		c[i] = config.Clean(n)
	}
	return strings.Join(c, ", ")
}

// proofRows are the detail rows for a proof; a list that is empty gets no row.
func (p revokeProof) rows() []cliframe.Row {
	var rows []cliframe.Row
	if len(p.Applied) > 0 {
		rows = append(rows, cliframe.Row{Label: "proved by applied record", Value: cleanList(p.Applied)})
	}
	if len(p.Stored) > 0 {
		rows = append(rows, cliframe.Row{Label: "proved by stored record", Value: cleanList(p.Stored)})
	}
	return rows
}

// readWait is apply.NATS.ReadWait for every transport mashctl makes: zero, so every read takes its whole window. Only
// the tests set it.
var readWait time.Duration

// revRead is how long keyRevokedAt collects the stored copies of the account JWT.
type revRead int

const (
	revReadFull  revRead = iota // over the full window
	revReadQuick                // until the expected number of replies
)

// keyRevokedAt reports how the account JWTs of the servers revoke the user key pub: the latest and the earliest time of
// any server's copy, and whether any or every copy does. read is revReadFull, or revReadQuick for a caller that cannot
// wait for the full window (apply.KeyRevocationQuick). A test replaces it.
var keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, pub string, read revRead) (apply.KeyRevocationTimes, error) {
	return readAccountOf(ctx, cfg, env, servers, func(ctx context.Context, p apply.RevokeParams) (apply.KeyRevocationTimes, error) {
		if read == revReadQuick {
			return apply.KeyRevocationQuick(ctx, p, pub)
		}
		return apply.KeyRevocation(ctx, p, pub)
	})
}

// keysRevokedAt is keyRevokedAt over the full window for several keys from one read (apply.KeyRevocations). A test
// replaces it.
var keysRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, pubs []string) (map[string]apply.KeyRevocationTimes, error) {
	return readAccountOf(ctx, cfg, env, servers, func(ctx context.Context, p apply.RevokeParams) (map[string]apply.KeyRevocationTimes, error) {
		return apply.KeyRevocations(ctx, p, pubs)
	})
}

// signingRevokedAt is keyRevokedAt over the full window for pub, a key to be signed, and for the earlier keys of its
// address, all from one read (apply.KeyRevocations). A test replaces it.
var signingRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, pub string, earlier []string) (map[string]apply.KeyRevocationTimes, error) {
	return readAccountOf(ctx, cfg, env, servers, func(ctx context.Context, p apply.RevokeParams) (map[string]apply.KeyRevocationTimes, error) {
		return apply.KeyRevocations(ctx, p, append([]string{pub}, earlier...))
	})
}

// readResolver is what readAccountOf reads through; a test replaces it.
var readResolver = func(nc *nats.Conn, servers int) apply.Resolver {
	return accountResolver(nc, servers)
}

// readAccountOf opens the key store, connects with the system account credentials and runs read over every server.
func readAccountOf[T any](ctx context.Context, cfg config.Config, env func(string) string, servers int, read func(context.Context, apply.RevokeParams) (T, error)) (T, error) {
	var zero T
	keyDir, err := ctlkeys.DirFor(cfg, env)
	if err != nil {
		return zero, err
	}
	ks, err := ctlkeys.Open(keyDir, cfg.SigningKeyPub)
	if err != nil {
		return zero, err
	}
	if _, err := sysCredsPath("", env, cfg); err != nil {
		return zero, err
	}
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return zero, err
	}
	defer nc.Close()
	ctx, cancel := context.WithTimeout(ctx, applyDeadline)
	defer cancel()
	return read(ctx, apply.RevokeParams{Keys: ks, Resolver: readResolver(nc, servers), Servers: servers})
}

// serverCount is the number of servers a revocation must be confirmed on: the servers in the configuration (the
// comma list config.json "servers" gives) when it lists two or more. One listed server is 0 (none declared), so the
// ping decides: a reply that names a cluster is refused (apply.ServerSet.Complete), never confirmed by one server.
func serverCount(cfg config.Config) int {
	n := 0
	for _, p := range strings.Split(cfg.URL, ",") {
		if strings.TrimSpace(p) != "" {
			n++
		}
	}
	if n < 2 {
		return 0
	}
	return n
}

// refuseFutureIssued refuses to revoke a user whose current JWT claims it was issued after now, the time the
// revocation would carry: NATS honours a revocation only for JWTs issued at or before it, so that JWT would stay valid.
// Nothing has been changed when it returns an error.
func refuseFutureIssued(name string, claims *jwt.UserClaims, now time.Time) error {
	if claims == nil {
		return nil
	}
	if iat := time.Unix(claims.IssuedAt, 0).UTC(); iat.After(now) {
		return fmt.Errorf("%s's current creds JWT claims it was issued in the future (%s): the revocation would not cover it; fix this machine's clock (or the machine that minted it) and run again; nothing was changed", name, iat.Format(time.RFC3339))
	}
	return nil
}

// credsIssuedClaims returns the claims of the creds file at path for user. A missing file is no JWT to check (nil,
// nil). A file that exists but cannot be read, parsed or decoded is an error: the check cannot be made, so the caller
// must refuse rather than revoke blind. A symlink is followed and its target checked; a dangling one is missing. The error never carries file content. A file that decodes but names another
// subject is deliberately skipped (nil, nil): it is not this user's JWT, so its issue time says nothing about the
// revocation.
func credsIssuedClaims(path, user string) (*jwt.UserClaims, error) {
	// Stat follows a symlink (creds on a secret mount are links), so the target is what is checked. A dangling link
	// has no JWT. A target that is not a regular file is refused here, before any open that could block on it.
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("creds file %s exists but cannot be read: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("creds file %s exists but is not a regular file", path)
	}
	raw, err := readCreds(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil // removed between the two calls
		}
		return nil, fmt.Errorf("creds file %s exists but cannot be read: %w", path, err)
	}
	defer clear(raw)
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return nil, fmt.Errorf("creds file %s exists but holds no readable JWT", path)
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return nil, fmt.Errorf("creds file %s exists but its JWT cannot be decoded", path)
	}
	if uc.Subject != user {
		return nil, nil
	}
	return uc, nil
}
