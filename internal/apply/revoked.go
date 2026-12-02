package apply

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/jwt/v2"
)

// accountClaims reads the account JWT from every server and returns each distinct verified copy. It is a read, and it
// refuses to answer unless it has seen every server: the server set must be complete (as RevokeUsers requires), every
// expected server must answer the lookup, every server must hold a JWT, and every copy must verify against the
// operator trust. A silent, unverifiable or incomplete set is an error.
func accountClaims(ctx context.Context, p RevokeParams) ([]*jwt.AccountClaims, error) {
	if p.Servers < 0 {
		return nil, fmt.Errorf("revoked: MASH_SERVERS must be a positive number, got %d", p.Servers)
	}
	trust, err := LoadTrust(p.Keys)
	if err != nil {
		return nil, fmt.Errorf("revoked: %w", err)
	}
	acctKP, acctPub, err := p.Keys.Account()
	if err != nil {
		return nil, err
	}
	acctKP.Wipe()
	set, kerr := p.Resolver.Servers(ctx)
	expect := serverExpect(set, p.Servers)
	if errors.Is(kerr, ErrServerSetRefused) {
		return nil, fmt.Errorf("refusing: %w", kerr)
	}
	if !set.Complete(p.Servers) {
		why := set.Why(p.Servers)
		if kerr != nil {
			why = kerr.Error()
		}
		return nil, fmt.Errorf("refusing: %s", notCompleteRefusal(why))
	}
	toks, err := p.Resolver.LookupAll(ctx, acctPub, expect)
	if err != nil && len(toks) == 0 {
		return nil, fmt.Errorf("revoked: look up the account JWT: %w", err)
	}
	if len(toks) < expect {
		return nil, fmt.Errorf("refusing: %s", shortRefusal(fmt.Sprintf("only %d of %d servers answered the account lookup", len(toks), expect)))
	}
	var out []*jwt.AccountClaims
	seen := map[string]bool{}
	for _, t := range toks {
		if t == "" {
			return nil, errors.New("revoked: a server holds no account JWT, so its copy cannot be read")
		}
		if seen[t] {
			continue
		}
		seen[t] = true
		claims, err := VerifyAccountJWT(t, acctPub, trust)
		if err != nil {
			return nil, fmt.Errorf("refusing the resolver's account JWT: %w", err)
		}
		out = append(out, claims)
	}
	return out, nil
}

// KeyRevoked reports whether any server's copy of the account JWT revokes the user public key pub (at any time). It
// refuses to answer "not revoked" unless it has seen every server (see accountClaims). Servers may hold different
// copies, so one copy that lacks a revocation proves nothing; the key is revoked if any copy names it.
func KeyRevoked(ctx context.Context, p RevokeParams, pub string) (bool, error) {
	copies, err := accountClaims(ctx, p)
	if err != nil {
		return false, err
	}
	for _, c := range copies {
		if _, ok := c.Revocations[pub]; ok {
			return true, nil
		}
	}
	return false, nil
}

// KeyRevocationTimes is what the servers' copies of the account JWT say about the revocation of one user key.
type KeyRevocationTimes struct {
	// Latest is the latest time any copy revokes the key at; a user JWT of the key issued at or before it is refused by
	// the server holding that copy. Zero when no copy names the key.
	Latest time.Time
	// Earliest is the earliest time over every copy; a copy that does not name the key counts as never revoking, so
	// Earliest is zero unless All. A user JWT issued at or before Earliest is refused by every server.
	Earliest time.Time
	// Any is true when some copy names the key, All when every copy does.
	Any, All bool
}

// KeyRevocation reports how the servers' copies of the account JWT revoke the user public key pub. It reads as
// KeyRevoked does and refuses to answer unless it has seen every server.
func KeyRevocation(ctx context.Context, p RevokeParams, pub string) (KeyRevocationTimes, error) {
	copies, err := accountClaims(ctx, p)
	if err != nil {
		return KeyRevocationTimes{}, err
	}
	var out KeyRevocationTimes
	named := 0
	for _, c := range copies {
		t, ok := c.Revocations[pub]
		if !ok {
			continue
		}
		at := time.Unix(t, 0).UTC()
		if named == 0 || at.After(out.Latest) {
			out.Latest = at
		}
		if named == 0 || at.Before(out.Earliest) {
			out.Earliest = at
		}
		named++
	}
	out.Any = named > 0
	out.All = named > 0 && named == len(copies)
	if !out.All {
		out.Earliest = time.Time{}
	}
	return out, nil
}
