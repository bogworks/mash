package apply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/config"
)

// baseJWT is the account JWT a writer (apply, revoke) builds its update from: the newest copy any server holds.
type baseJWT struct {
	token  string // "" when no server has a JWT for the account
	claims *jwt.AccountClaims
	// warn is "" when every answering server holds the base, else a neutral line naming how many hold an older copy.
	warn string
	// short is "" when at least expect servers answered the lookup, else the neutral sentence saying how many did. A
	// writer refuses on it; a read-only run prints it as a warning.
	short string
	// records is every verified record the lookup read, the base among them: the applied ones and the stored copies,
	// older ones too.
	records []*jwt.AccountClaims
	// others is every stored copy for this account that is validly signed by a key that is not an accepted issuer.
	// Only its revocations are read (CarryRevocations).
	others []*jwt.AccountClaims
	// applied is the record that every server which has loaded the account applies, "" when none has or they differ. It
	// is not the base when a stored copy is newer, as after a push no server applied.
	applied string
}

// revoking is every record whose revocations a write from the base keeps.
func (b baseJWT) revoking() []*jwt.AccountClaims {
	return append(slices.Clip(b.records), b.others...)
}

// CarryRevocations adds to claims every revocation a record of records holds, each at the latest time any of them or
// claims has, and reports whether claims changed (ADR 0282). Nothing else of a record is read.
func CarryRevocations(claims *jwt.AccountClaims, records []*jwt.AccountClaims) bool {
	changed := false
	for _, c := range records {
		for k, at := range c.Revocations {
			if got, ok := claims.Revocations[k]; ok && got >= at {
				continue
			}
			if claims.Revocations == nil {
				claims.Revocations = jwt.RevocationList{}
			}
			claims.Revocations[k] = at
			changed = true
		}
	}
	return changed
}

// RevokingRecords reads the account record as a revocation does and returns every record whose revocations a write
// keeps (ADR 0282), for a writer outside this package. servers is the operator's server count, 0 when unknown. As
// RevokeUsers does, it refuses a server set that is not complete, a listed server that does not answer and a lookup
// that fewer servers answered than the set says.
func RevokingRecords(ctx context.Context, r Resolver, acct string, trust Trust, servers int) ([]*jwt.AccountClaims, error) {
	set, kerr := r.Servers(ctx)
	if errors.Is(kerr, ErrServerSetRefused) {
		return nil, fmt.Errorf("read the account records: %w", kerr)
	}
	if !set.Complete(servers) {
		why := set.Why(servers)
		if kerr != nil {
			why = kerr.Error()
		}
		return nil, errors.New(notCompleteRefusal(why))
	}
	b, err := lookupBase(ctx, r, acct, trust, serverExpect(set, servers), set.Servers, "read the account records")
	if err != nil {
		return nil, err
	}
	if b.short != "" {
		return nil, errors.New(shortRefusal(b.short))
	}
	return b.revoking(), nil
}

// serverExpect is the number of servers a lookup should wait for: what the ping and the inventory say, or 0 (unknown,
// so the lookup ends when no new reply arrived for a settle period).
func serverExpect(set ServerSet, inventory int) int {
	return max(set.need(inventory), len(set.Names))
}

func isoTime(unix int64) string { return time.Unix(unix, 0).UTC().Format("2006-01-02T15:04:05Z") }

// lookupBase returns the base record of a write: the record with the newest iat among every record a server applies now
// (AppliedAll, the servers that loaded the account) and every stored copy (LookupAll) that passes the local check
// (VerifyAccountJWT). expect is the known server count, 0 when unknown. The stored copies are always read: a server
// that has not loaded the account may hold a newer record than the ones applied, and a write built on the older one
// would lower its revocations. The stored copies are collected over the full window (LookupFullWindow), so a fast reply
// cannot stand in for a slow server. A stored copy that fails the local check is never a base and is skipped, except that
// when nothing else is left to build on the check's error is returned (ADR 0207). An applied record that fails it is refused, as
// is a server that answers the applied-record request with an error. Every listed server (the ping's servers, by
// ID) must answer the applied-record request: an unlisted server's answer cannot stand in for a silent listed one, and
// a listed server that is silent is a refusal naming it; with no listed servers only the count expect is checked.
// Two different records with the same newest iat across the applied records and the stored copies together are refused
// as ambiguous, even with the same jti: a stored copy is the applied record only when the two tokens are equal byte for
// byte. Applied records tied with each other are not refused before the stored copies are read: a verified stored copy
// newer than both is the base and settles the tie, if it keeps the revocations of every record a server applies.
// Older copies decide nothing: they are reported in warn, and the push that follows brings every server to the newest; when the base is a stored copy newer
// than every applied record, warn says so. A resolver that answers with no JWT at all yields an empty token. what
// names the step in a transport error. A stored-copy reply that was dropped (refused, malformed or oversized, or cut by a
// transport error) refuses the write, even when other replies came; a server that does not answer is only a shortfall.
func lookupBase(ctx context.Context, r Resolver, acct string, trust Trust, expect int, listed []ServerRef, what string) (baseJWT, error) {
	// The stored copies are read while the applied records are: each read waits out its whole window. On a return before
	// the stored copies are used, the context is cancelled but their read does not stop at once: NextMsg waits out its
	// window in the background (up to 5 s), and the result is dropped.
	storedCtx, stopStored := context.WithCancel(ctx)
	defer stopStored()
	type storedRead struct {
		toks []string
		err  error
	}
	storedCh := make(chan storedRead, 1)
	go func() {
		toks, err := lookupFull(storedCtx, r, acct)
		storedCh <- storedRead{toks, err}
	}()
	applied, err := r.AppliedAll(ctx, acct)
	if err != nil {
		return baseJWT{}, fmt.Errorf("%s: asking the servers for the account record they apply: %w", what, err)
	}
	for _, l := range listed {
		if _, ok := applied[l.ID]; !ok {
			n := l.Name
			if n == "" {
				n = l.ID
			}
			return baseJWT{}, fmt.Errorf("%s: server %s did not answer the account record request", what, config.Clean(n))
		}
	}
	ids := make([]string, 0, len(applied))
	for id := range applied {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var loaded []string
	for _, id := range ids {
		a := applied[id]
		if a.Err != "" {
			n := a.Name
			if n == "" {
				n = id
			}
			return baseJWT{}, fmt.Errorf("%s: server %s could not report the account record it applies: %s", what, config.Clean(n), a.Err)
		}
		if a.Loaded() {
			loaded = append(loaded, a.JWT)
		}
	}
	appliedShort := ""
	if expect > 0 && len(applied) < expect {
		appliedShort = fmt.Sprintf("only %d of %d servers answered the account record request", len(applied), expect)
	}
	var ab baseJWT
	var records []*jwt.AccountClaims    // every verified record read (baseJWT.records)
	var allRecords []*jwt.AccountClaims // set when applied records tie at the newest iat: every verified applied record
	if len(loaded) > 0 {
		// Verify the applied records and find the newest iat. One record at it is the applied base (chooseBase keeps
		// its warning). Different records tied at it are not refused yet: a verified stored copy newer than both
		// settles the tie, so the tie is decided over the pooled candidates below (ADR 0207).
		var newest int64
		var tied []string
		var tiedClaims *jwt.AccountClaims
		var every []*jwt.AccountClaims // the claims of every verified applied record, tied or older
		for _, t := range loaded {
			c, verr := VerifyAccountJWT(t, acct, trust)
			if verr != nil {
				return baseJWT{}, fmt.Errorf("refusing the resolver's account JWT: %w", verr)
			}
			every = append(every, c)
			switch {
			case len(tied) == 0 || c.IssuedAt > newest:
				newest, tied, tiedClaims = c.IssuedAt, []string{t}, c
			case c.IssuedAt == newest && !slices.Contains(tied, t):
				tied = append(tied, t)
			}
		}
		records = append(records, every...)
		if len(tied) == 1 {
			if ab, err = chooseBase(loaded, acct, trust, 0); err != nil {
				return baseJWT{}, err
			}
		} else {
			ab = baseJWT{claims: tiedClaims} // token "" : no applied record is the base yet
			allRecords = every               // an older record's revocation counts too (ADR 0229)
		}
	}
	loadedSet := map[string]bool{}
	for _, t := range loaded {
		loadedSet[t] = true
	}
	stored := <-storedCh
	toks, err := stored.toks, stored.err
	if err != nil {
		return baseJWT{}, fmt.Errorf("%s: %w", what, err)
	}
	storedShort := ""
	// A server that joined after the count was taken answers the applied request: its stored copy is expected too
	// (#2906).
	if want := max(expect, len(applied)); expect > 0 && len(toks) < want {
		storedShort = fmt.Sprintf("only %d of %d servers answered the account lookup", len(toks), want)
	}
	// Only a stored copy that passes the local check can be a base. One that is not newer than the applied base cannot
	// change it and is left out.
	var cands []string
	var skipped error
	var others []*jwt.AccountClaims
	seen := map[string]bool{}
	for _, t := range toks {
		if t == "" {
			if ab.claims == nil {
				cands = append(cands, t) // a server with no JWT counts as older, in the warning
			}
			continue
		}
		if seen[t] {
			continue
		}
		seen[t] = true
		c, verr := VerifyAccountJWT(t, acct, trust)
		if verr != nil {
			// DecodeAccountClaims checks the signature against the record's own issuer.
			if o, derr := jwt.DecodeAccountClaims(t); derr == nil && o.Subject == acct {
				others = append(others, o)
			}
			if skipped == nil {
				skipped = fmt.Errorf("refusing the resolver's account JWT: %w", verr)
			}
			continue
		}
		records = append(records, c)
		if ab.claims != nil {
			if c.IssuedAt < ab.claims.IssuedAt {
				continue
			}
			if loadedSet[t] {
				continue // a record that is applied, as stored: the same token, byte for byte
			}
		}
		cands = append(cands, t)
	}
	if ab.claims != nil {
		cands = append(cands, loaded...)
	}
	if len(cands) == 0 || (ab.claims == nil && !slices.ContainsFunc(cands, func(t string) bool { return t != "" }) && skipped != nil) {
		if skipped != nil {
			return baseJWT{}, skipped
		}
		return baseJWT{short: firstNonEmpty(appliedShort, storedShort)}, nil
	}
	if ab.claims == nil { // no server applies the account: the stored copies only
		b, err := chooseBase(cands, acct, trust, 0)
		if err != nil {
			return b, err
		}
		b.short = firstNonEmpty(appliedShort, storedShort)
		b.records, b.others = records, others
		return b, nil
	}
	b, err := chooseBase(cands, acct, trust, 0)
	if err != nil {
		return b, err
	}
	if ab.token != "" && b.token == ab.token {
		b = ab
	} else {
		if key := MissingRevocation(b.claims, allRecords); key != "" {
			return baseJWT{}, fmt.Errorf("%s: the stored account record (iat %s) does not keep the revocation of key %s that a server applies; refusing to write from it", what, isoTime(b.claims.IssuedAt), config.Clean(key))
		}
		b.warn = fmt.Sprintf("the base is a stored copy newer than any record a server applies (iat %s)", isoTime(b.claims.IssuedAt))
	}
	b.short = firstNonEmpty(appliedShort, storedShort)
	b.records, b.others = records, others
	if len(loadedSet) == 1 {
		b.applied = loaded[0]
	}
	return b, nil
}

// lookupFull collects every stored copy over the full window. Any error is returned, also when some replies came.
func lookupFull(ctx context.Context, r Resolver, acct string) ([]string, error) {
	toks, err := r.LookupAll(ctx, acct, LookupFullWindow)
	if err != nil && len(toks) > 0 {
		err = fmt.Errorf("a server's reply to the account lookup was refused: %w", err)
	}
	return toks, err
}

// MissingRevocation returns the first public key (in sorted order) that a record of records revokes and base does not
// revoke at the same or a later time, or "" when base keeps every revocation (ADR 0114, ADR 0229).
func MissingRevocation(base *jwt.AccountClaims, records []*jwt.AccountClaims) string {
	var missing []string
	for _, c := range records {
		for k, at := range c.Revocations {
			if got, ok := base.Revocations[k]; !ok || got < at {
				missing = append(missing, k)
			}
		}
	}
	if len(missing) == 0 {
		return ""
	}
	sort.Strings(missing)
	return missing[0]
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// chooseBase picks the newest verified copy among the replies toks of a lookup that waited for expect servers.
func chooseBase(toks []string, acct string, trust Trust, expect int) (baseJWT, error) {
	type copyT struct {
		claims *jwt.AccountClaims
		n      int
	}
	copies := map[string]*copyT{}
	var empty int
	for _, t := range toks {
		if t == "" {
			empty++
			continue
		}
		if c, ok := copies[t]; ok {
			c.n++
			continue
		}
		claims, verr := VerifyAccountJWT(t, acct, trust)
		if verr != nil {
			return baseJWT{}, fmt.Errorf("refusing the resolver's account JWT: %w", verr)
		}
		copies[t] = &copyT{claims: claims, n: 1}
	}
	short := ""
	if expect > 0 && len(toks) < expect {
		short = fmt.Sprintf("only %d of %d servers answered the account lookup", len(toks), expect)
	}
	if len(copies) == 0 {
		return baseJWT{short: short}, nil
	}
	var newest int64
	for _, c := range copies {
		newest = max(newest, c.claims.IssuedAt)
	}
	var top []string
	for t, c := range copies {
		if c.claims.IssuedAt == newest {
			top = append(top, t)
		}
	}
	if len(top) > 1 {
		sort.Strings(top)
		var parts []string
		for _, t := range top {
			sum := sha256.Sum256([]byte(t))
			parts = append(parts, fmt.Sprintf("sha %s on %d server(s)", hex.EncodeToString(sum[:4]), copies[t].n))
		}
		return baseJWT{}, fmt.Errorf("the servers hold %d distinct account JWTs issued at the same time (iat %s; %s): the records differ and which one is current cannot be told, so none is used; make the servers agree (for example with nsc push or by restoring the lagging server), then run the command again", len(top), isoTime(newest), strings.Join(parts, ", "))
	}
	b := baseJWT{token: top[0], claims: copies[top[0]].claims, short: short}
	older := empty
	var iats []string
	seen := map[int64]bool{}
	for t, c := range copies {
		if t == top[0] {
			continue
		}
		older += c.n
		if !seen[c.claims.IssuedAt] {
			seen[c.claims.IssuedAt] = true
		}
	}
	var keys []int64
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, k := range keys {
		iats = append(iats, isoTime(k))
	}
	if empty > 0 {
		iats = append(iats, "no JWT")
	}
	if older > 0 {
		b.warn = fmt.Sprintf("%d of %d servers hold an older copy (iat %s); building from the newest (iat %s)", older, len(toks), strings.Join(iats, ", "), isoTime(newest))
	}
	return b, nil
}

// shortRefusal is the refusal of a write whose lookup was not answered by every known server: the silent one may hold a
// newer copy than the one a write would build from.
func shortRefusal(short string) string {
	return short + "; mashctl will not write from a copy that may be older than the newest one a silent server holds. Bring the silent server back and run it again. The lookup does not say which server was silent. If the count is wrong, list every server under `servers` in the setup file and run mashctl init --config"
}

// notCompleteRefusal is the refusal of a write whose server set could not be confirmed complete before anything is
// created or pushed.
func notCompleteRefusal(why string) string {
	return fmt.Sprintf("the server set could not be verified (%s); a write needs a complete, confirmed server set. Fix the cause (or list every server under `servers` in the setup file and run mashctl init --config) and run it again", why)
}

// readBack proves the pushed record want on every server of servers and every server that answers (Prove): each server applies it (the record ID
// it reports) or, where it has not loaded the account, stores it. It tries again, tries times with wait between,
// until all are proved. "" with the proof is a match, else what was found.
func readBack(ctx context.Context, r Resolver, acct string, trust Trust, servers []ServerRef, tries int, wait time.Duration, want string) (WriteProof, string) {
	if tries <= 0 {
		tries = defaultVerifyTries
	}
	if wait <= 0 {
		wait = defaultVerifyWait
	}
	last := ""
	var proof WriteProof
	for i := 0; i < tries; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return WriteProof{}, "the check was interrupted: " + ctx.Err().Error()
			case <-time.After(wait):
			}
		}
		p, err := Prove(ctx, r, acct, want, servers, trust)
		if err != nil {
			// A failed read says nothing of what the servers apply now: the proof of an earlier try is dropped.
			last, proof = "could not be read back: "+err.Error(), WriteProof{}
			continue
		}
		proof = p
		if p.All() {
			return p, ""
		}
		last = NotProvedText(p, p.Proved()+len(p.NotProved))
	}
	return proof, last
}

// NotProvedText says which servers of a write are not proved, each with its reason.
func NotProvedText(p WriteProof, total int) string {
	if len(p.NotProved) == 0 {
		return "has no server to prove the update on"
	}
	names := make([]string, 0, len(p.NotProved))
	for n := range p.NotProved {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = config.Clean(n) + " (" + p.NotProved[n] + ")"
	}
	return fmt.Sprintf("could not prove the update on %d of %d servers: %s", len(names), total, strings.Join(parts, "; "))
}

// CurrentAccountClaims is the account's newest JWT, verified against trust, for a reader that acts on it (the issue
// service checks a signing key's scope with it). servers is the declared server count (the configuration's servers; 0 none
// given). It returns an error unless the server set is complete (ServerSet.Complete) and every
// expected server answered the lookup: a silent server may hold a newer JWT that removed or narrowed a key, so the
// answers of the others do not decide. A lookup error on any answering server is an error, not a skipped reply. Only a
// complete set is compared: the highest iat wins (see chooseBase, which refuses a copy that does not verify and two
// different copies with the same iat). The copy is the newest of the applied records and the valid stored copies
// (lookupBase). An account no server has a JWT for is an error.
func CurrentAccountClaims(ctx context.Context, r Resolver, acct string, trust Trust, servers int) (*jwt.AccountClaims, error) {
	set, err := r.Servers(ctx)
	if err != nil {
		return nil, fmt.Errorf("server set: %w", err)
	}
	if !set.Complete(servers) {
		return nil, fmt.Errorf("the server set is not complete (%s): the account JWT must be read from every expected server, so list every server under `servers` in the setup file and run mashctl init --config (a named cluster needs it)", set.Why(servers))
	}
	b, err := lookupBase(ctx, r, acct, trust, serverExpect(set, servers), set.Servers, "account JWT lookup")
	if err != nil {
		return nil, err
	}
	if b.short != "" {
		return nil, fmt.Errorf("%s: a silent server may hold a newer JWT", b.short)
	}
	if b.claims == nil {
		return nil, fmt.Errorf("no server holds a JWT for account %s", acct)
	}
	return b.claims, nil
}

// ErrServerHasNoAccountJWT is what AccountClaimsCopies wraps when a server that answered holds no JWT for the account.
var ErrServerHasNoAccountJWT = errors.New("a server holds no account JWT")

// AccountClaimsCopies is every distinct account JWT the servers hold, each verified against trust, newest first, for a
// reader that must hold every copy to a rule (the doctor's signing key check: an older copy that lacks the key is
// still one a server may act on). It shares CurrentAccountClaims's completeness and all-servers-answered checks, and
// refuses a copy that does not verify. A server that holds no JWT is not hidden: it is an error wrapping
// ErrServerHasNoAccountJWT (with how many servers hold none), because that server cannot accept the users a key signs.
func AccountClaimsCopies(ctx context.Context, r Resolver, acct string, trust Trust, servers int) ([]*jwt.AccountClaims, error) {
	toks, _, err := completeLookup(ctx, r, acct, servers)
	if err != nil {
		return nil, err
	}
	empty := 0
	for _, t := range toks {
		if t == "" {
			empty++
		}
	}
	if empty > 0 {
		if empty == len(toks) {
			return nil, fmt.Errorf("no server holds a JWT for account %s: %w", acct, ErrServerHasNoAccountJWT)
		}
		return nil, fmt.Errorf("%d of %d servers hold no JWT for account %s: %w", empty, len(toks), acct, ErrServerHasNoAccountJWT)
	}
	seen := map[string]bool{}
	var out []*jwt.AccountClaims
	for _, t := range toks {
		if seen[t] {
			continue
		}
		seen[t] = true
		claims, verr := VerifyAccountJWT(t, acct, trust)
		if verr != nil {
			return nil, fmt.Errorf("refusing the resolver's account JWT: %w", verr)
		}
		out = append(out, claims)
	}
	if len(out) == 0 { // no answer at all: nothing shows the key listed
		return nil, fmt.Errorf("no server answered for account %s: %w", acct, ErrServerHasNoAccountJWT)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].IssuedAt > out[j].IssuedAt })
	return out, nil
}

// completeLookup is the part CurrentAccountClaims and AccountClaimsCopies share: the server set must be complete and
// every expected server must have answered the account JWT lookup. It returns the answers and the expected count.
func completeLookup(ctx context.Context, r Resolver, acct string, servers int) ([]string, int, error) {
	set, err := r.Servers(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("server set: %w", err)
	}
	if !set.Complete(servers) {
		return nil, 0, fmt.Errorf("the server set is not complete (%s): the account JWT must be read from every expected server, so list every server under `servers` in the setup file and run mashctl init --config (a named cluster needs it)", set.Why(servers))
	}
	need := serverExpect(set, servers)
	toks, err := r.LookupAll(ctx, acct, need)
	if err != nil {
		return nil, 0, fmt.Errorf("account JWT lookup: %w", err)
	}
	if len(toks) < need {
		return nil, 0, fmt.Errorf("only %d of %d servers answered the account JWT lookup: a silent server may hold a newer JWT", len(toks), need)
	}
	return toks, need, nil
}
