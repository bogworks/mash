package apply

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/config"
)

// accountClaims reads the account JWT from every server and returns each distinct verified copy. It is a read, and it
// refuses to answer unless it has seen every server: the server set must be complete (as RevokeUsers requires), every
// expected server must answer the lookup, every server must hold a JWT, and every copy must verify against the
// operator trust. A silent, unverifiable or incomplete set is an error.
func accountClaims(ctx context.Context, p RevokeParams) ([]*jwt.AccountClaims, error) {
	read, err := storedClaims(ctx, p, false)
	return read.claims, err
}

// accountRead is what storedClaims read, with what it judged the answers by.
type accountRead struct {
	claims []*jwt.AccountClaims // each distinct stored copy, verified
	tokens map[string]bool      // the same copies, as the servers sent them
	acct   string
	trust  Trust
	set    ServerSet
	expect int
}

// storedClaims is accountClaims that also returns what it judged by. With full, the stored copies are collected over the
// full window, so a fast extra reply cannot stand in for a slow server, and any lookup error is a refusal. Without it the
// lookup stops at the expected number of replies.
func storedClaims(ctx context.Context, p RevokeParams, full bool) (accountRead, error) {
	var none accountRead
	if p.Servers < 0 {
		return none, fmt.Errorf("revoked: MASH_SERVERS must be a positive number, got %d", p.Servers)
	}
	trust, err := LoadTrust(p.Keys)
	if err != nil {
		return none, fmt.Errorf("revoked: %w", err)
	}
	acctKP, acctPub, err := p.Keys.Account()
	if err != nil {
		return none, err
	}
	acctKP.Wipe()
	set, kerr := p.Resolver.Servers(ctx)
	expect := serverExpect(set, p.Servers)
	if errors.Is(kerr, ErrServerSetRefused) {
		return none, fmt.Errorf("refusing: %w", kerr)
	}
	if !set.Complete(p.Servers) {
		why := set.Why(p.Servers)
		if kerr != nil {
			why = kerr.Error()
		}
		return none, fmt.Errorf("refusing: %s", notCompleteRefusal(why))
	}
	replies := expect
	if full {
		replies = LookupFullWindow
	}
	toks, err := p.Resolver.LookupAll(ctx, acctPub, replies)
	if err != nil && (full || len(toks) == 0) {
		return none, fmt.Errorf("revoked: look up the account JWT: %w", err)
	}
	if len(toks) < expect {
		return none, fmt.Errorf("refusing: %s", shortRefusal(fmt.Sprintf("only %d of %d servers answered the account lookup", len(toks), expect)))
	}
	var out []*jwt.AccountClaims
	seen := map[string]bool{}
	for _, t := range toks {
		if t == "" {
			return none, errors.New("revoked: a server holds no account JWT, so its copy cannot be read")
		}
		if seen[t] {
			continue
		}
		seen[t] = true
		claims, err := VerifyAccountJWT(t, acctPub, trust)
		if err != nil {
			return none, fmt.Errorf("refusing the resolver's account JWT: %w", err)
		}
		out = append(out, claims)
	}
	return accountRead{claims: out, tokens: seen, acct: acctPub, trust: trust, set: set, expect: expect}, nil
}

// listedName is the name of a listed server, or its ID when it reports none, fit to print.
func listedName(l ServerRef) string {
	if l.Name == "" {
		return config.Clean(l.ID)
	}
	return config.Clean(l.Name)
}

// appliedClaims returns each record a server applies now (AppliedAll) that is not among the stored copies of read,
// verified. As in lookupBase, every listed server must answer, an answer with an error is refused naming the server,
// fewer answers than expected are refused and every loaded record must verify. A server that has not loaded the account
// has no applied record, which is not an error.
func appliedClaims(ctx context.Context, p RevokeParams, read accountRead) ([]*jwt.AccountClaims, error) {
	applied, err := p.Resolver.AppliedAll(ctx, read.acct)
	if err != nil {
		return nil, fmt.Errorf("revoked: asking the servers for the account record they apply: %w", err)
	}
	for _, l := range read.set.Servers {
		if _, ok := applied[l.ID]; !ok {
			return nil, fmt.Errorf("refusing: server %s did not answer the account record request", listedName(l))
		}
	}
	ids := make([]string, 0, len(applied))
	for id := range applied {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []*jwt.AccountClaims
	seen := map[string]bool{}
	for _, id := range ids {
		a := applied[id]
		if a.Err != "" {
			n := a.Name
			if n == "" {
				n = id
			}
			return nil, fmt.Errorf("refusing: server %s could not report the account record it applies: %s", config.Clean(n), a.Err)
		}
		if !a.Loaded() || seen[a.JWT] || read.tokens[a.JWT] {
			continue
		}
		seen[a.JWT] = true
		claims, err := VerifyAccountJWT(a.JWT, read.acct, read.trust)
		if err != nil {
			return nil, fmt.Errorf("refusing the resolver's account JWT: %w", err)
		}
		out = append(out, claims)
	}
	if len(applied) < read.expect {
		return nil, fmt.Errorf("refusing: only %d of %d servers answered the account record request", len(applied), read.expect)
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

// Revocations is every revocation in any server's copy of the account JWT, with the latest time of each key. Like
// KeyRevoked it fails unless it has seen every server.
func Revocations(ctx context.Context, p RevokeParams) (map[string]time.Time, error) {
	copies, err := accountClaims(ctx, p)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for _, c := range copies {
		for key, at := range c.Revocations {
			if t := time.Unix(at, 0); t.After(out[key]) {
				out[key] = t
			}
		}
	}
	return out, nil
}

// RevocationsInEveryCopy is every key that all copies of the account JWT revoke, the stored ones (read over the full
// window) and those the servers apply, each with the earliest time: every server refuses a user JWT of the key issued at
// or before it. An account-wide entry (jwt.All) counts for every key. Like Revocations it fails unless it has seen every
// server.
func RevocationsInEveryCopy(ctx context.Context, p RevokeParams) (map[string]time.Time, error) {
	read, err := storedClaims(ctx, p, true)
	if err != nil {
		return nil, err
	}
	applied, err := appliedClaims(ctx, p, read)
	if err != nil {
		return nil, err
	}
	copies := append(read.claims, applied...)
	out := map[string]time.Time{}
	for _, c := range copies {
		for key := range c.Revocations {
			if at, ok := revokedInAll(copies, key); ok {
				out[key] = at
			}
		}
	}
	return out, nil
}

// revokedInAll is the earliest time at which one of copies revokes key, false when a copy does not revoke it. A copy
// revokes it at the later of its own entry and the account-wide one, as the server does.
func revokedInAll(copies []*jwt.AccountClaims, key string) (time.Time, bool) {
	var first time.Time
	for i, c := range copies {
		at, ok := c.Revocations[key]
		if all, has := c.Revocations[jwt.All]; has && (!ok || all > at) {
			at, ok = all, true
		}
		if !ok {
			return time.Time{}, false
		}
		if t := time.Unix(at, 0).UTC(); i == 0 || t.Before(first) {
			first = t
		}
	}
	return first, true
}
