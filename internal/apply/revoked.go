package apply

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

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
	var toks []string
	if full {
		toks, err = lookupFull(ctx, p.Resolver, acctPub)
	} else {
		toks, err = p.Resolver.LookupAll(ctx, acctPub, expect)
	}
	if err != nil && (full || len(toks) == 0) {
		return none, fmt.Errorf("revoked: look up the account JWT: %w", err)
	}
	if len(toks) < expect {
		return none, &shortLookupError{count: fmt.Sprintf("only %d of %d servers answered the account lookup", len(toks), expect), acct: acctPub, set: set}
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

// shortLookupError is storedClaims refusing because fewer servers answered the account lookup than expected. A lookup
// reply names no server; acct and set are what a caller needs to ask which one is silent.
type shortLookupError struct {
	count, acct string
	set         ServerSet
}

func (e *shortLookupError) Error() string { return "refusing: " + shortRefusal(e.count) }

// nameSilent is the refusal e with the listed servers that do not answer the account record request named. With none to
// name it is e. It is always an error.
func nameSilent(ctx context.Context, p RevokeParams, e *shortLookupError) error {
	applied, err := p.Resolver.AppliedAll(ctx, e.acct)
	if err != nil {
		return e
	}
	var names []string
	for _, l := range e.set.Servers {
		if _, ok := applied[l.ID]; !ok {
			names = append(names, listedName(l))
		}
	}
	if len(names) == 0 {
		return e
	}
	sort.Strings(names)
	return fmt.Errorf("refusing: server %s did not answer the account record request, and %s", strings.Join(names, ", "), e.count)
}

// listedName is the name of a listed server, or its ID when it reports none, fit to print.
func listedName(l ServerRef) string {
	if l.Name == "" {
		return config.Clean(l.ID)
	}
	return config.Clean(l.Name)
}

// CheckServerSet is an error unless every server is seen: the server set is complete and every expected server answers
// the account lookup with a copy that verifies (accountClaims). It says nothing about any revocation, and it does not
// wait for the full window.
func CheckServerSet(ctx context.Context, p RevokeParams) error {
	_, err := accountClaims(ctx, p)
	return err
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

// KeyRevocationTimes is what the servers' copies of the account JWT say about the revocation of one user key. A copy
// names the key when it has an entry for the key or an account-wide one (jwt.All), and revokes it at the later of the
// two, as the server does.
type KeyRevocationTimes struct {
	// Latest is the latest time any copy revokes the key at; a user JWT of the key issued at or before it is refused by
	// the server holding that copy. Zero when no copy names the key.
	Latest time.Time
	// Earliest is the earliest time over every copy; a copy that does not name the key counts as never revoking, so
	// Earliest is zero unless All. A user JWT issued at or before Earliest is refused by every server.
	Earliest time.Time
	// Any is true when some copy names the key, All when every copy does.
	Any, All bool
	// Own is true when some copy has an entry for the key itself, not only the account-wide one.
	Own bool
}

// KeyRevocation reports how the servers' copies of the account JWT, stored and applied, revoke the user public key pub.
// It reads the stored copies over the full window (lookupFull) and the applied records as appliedClaims does, and
// refuses to answer unless it has seen every server. A server may apply a record other than the one it stores. It
// counts an account-wide entry, so the times must be compared with the issue time of the JWT in question.
func KeyRevocation(ctx context.Context, p RevokeParams, pub string) (KeyRevocationTimes, error) {
	return keyRevocation(ctx, p, pub, true)
}

// KeyRevocationQuick is KeyRevocation whose stored-copy lookup stops at the expected number of replies, so a fast reply
// from an unlisted server can stand in for a slow listed one and its copy is missed. It is for a caller short of time
// whose next step reads every copy.
func KeyRevocationQuick(ctx context.Context, p RevokeParams, pub string) (KeyRevocationTimes, error) {
	return keyRevocation(ctx, p, pub, false)
}

// KeyRevocations is KeyRevocation for several keys, answered by key from one read of the servers' copies.
func KeyRevocations(ctx context.Context, p RevokeParams, pubs []string) (map[string]KeyRevocationTimes, error) {
	copies, err := revocationCopies(ctx, p, true)
	if err != nil {
		return nil, err
	}
	out := make(map[string]KeyRevocationTimes, len(pubs))
	for _, pub := range pubs {
		out[pub] = revocationTimes(copies, pub)
	}
	return out, nil
}

func keyRevocation(ctx context.Context, p RevokeParams, pub string, full bool) (KeyRevocationTimes, error) {
	copies, err := revocationCopies(ctx, p, full)
	if err != nil {
		return KeyRevocationTimes{}, err
	}
	return revocationTimes(copies, pub), nil
}

// revocationCopies reads every copy of the account JWT that says how a key is revoked: the stored ones (over the full
// window with full) and the applied ones. A silent server is a refusal that names it when it can.
func revocationCopies(ctx context.Context, p RevokeParams, full bool) ([]*jwt.AccountClaims, error) {
	read, err := storedClaims(ctx, p, full)
	var short *shortLookupError
	if errors.As(err, &short) {
		return nil, nameSilent(ctx, p, short)
	}
	if err != nil {
		return nil, err
	}
	applied, err := appliedClaims(ctx, p, read)
	if err != nil {
		return nil, err
	}
	return append(read.claims, applied...), nil
}

// revocationTimes is what copies say about the revocation of the user key pub.
func revocationTimes(copies []*jwt.AccountClaims, pub string) KeyRevocationTimes {
	var out KeyRevocationTimes
	named := 0
	for _, c := range copies {
		if _, own := c.Revocations[revocationKey(pub)]; own {
			out.Own = true
		}
		t, ok := revocationOf(c, pub)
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
	return out
}

// revocationKey is the key a revocation list holds pub under: the library's canonical ID, which is the public key itself
// except for a post-quantum key.
func revocationKey(pub string) string {
	if id, err := nkeys.IDFromPublicKey(pub); err == nil {
		return id
	}
	return pub
}

// revocationOf is the time c revokes the user key pub at: the later of the key's own entry and the account-wide one.
// false when c has neither.
func revocationOf(c *jwt.AccountClaims, pub string) (int64, bool) {
	t, ok := c.Revocations[revocationKey(pub)]
	if all, has := c.Revocations[jwt.All]; has && (!ok || all > t) {
		return all, true
	}
	return t, ok
}

// Revocations is every revocation in any server's copy of the account JWT, stored or applied, with the latest time of
// each key. Like KeyRevocation it fails unless it has seen every server.
func Revocations(ctx context.Context, p RevokeParams) (map[string]time.Time, error) {
	copies, err := revocationCopies(ctx, p, true)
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

// RevocationsInEveryCopy is Revocations with only the keys that every copy of the account JWT revokes, stored or applied,
// each with the earliest time: every server refuses a user JWT of the key issued at or before it. An account-wide entry
// (jwt.All) counts for every key. Like Revocations it fails unless it has seen every server.
func RevocationsInEveryCopy(ctx context.Context, p RevokeParams) (map[string]time.Time, error) {
	copies, err := revocationCopies(ctx, p, true)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for _, c := range copies {
		for key := range c.Revocations {
			if t := revocationTimes(copies, key); t.All {
				out[key] = t.Earliest
			}
		}
	}
	return out, nil
}
