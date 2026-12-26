package apply

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/ctlkeys"
)

// ErrNotConfirmed wraps every failure after the revocation was pushed: the update may be on some servers or all of
// them, but it was not confirmed on every one. Running the revoke again is safe.
var ErrNotConfirmed = errors.New("the revocation was pushed but not confirmed")

// ConfirmError is an ErrNotConfirmed failure that knows how many servers confirmed the revocation (Confirmed) and how
// many servers there are (Listed).
type ConfirmError struct {
	Confirmed, Listed int
	Msg               string
	// Unapplied says that every server answered OK and none applies the pushed record (KeptPrevious).
	Unapplied bool
}

func (e *ConfirmError) Error() string        { return e.Msg }
func (e *ConfirmError) Is(target error) bool { return target == ErrNotConfirmed }

// Unapplied reports whether err's chain holds a ConfirmError of a push that no server applied.
func Unapplied(err error) bool {
	var ce *ConfirmError
	return errors.As(err, &ce) && ce.Unapplied
}

// ConfirmCounts returns the counts of a ConfirmError in err's chain.
func ConfirmCounts(err error) (confirmed, listed int, ok bool) {
	var ce *ConfirmError
	if errors.As(err, &ce) {
		return ce.Confirmed, ce.Listed, true
	}
	return 0, 0, false
}

// notConfirmed builds the ConfirmError for a push that acks acknowledged, out of the servers of set (or inventory,
// when that is more).
func notConfirmed(acks []ServerAck, set ServerSet, inventory int, format string, a ...any) error {
	k := 0
	for _, ack := range acks {
		if ack.OK() {
			k++
		}
	}
	n := len(set.Names)
	if inventory > n {
		n = inventory
	}
	if k > n {
		n = k
	}
	return &ConfirmError{Confirmed: k, Listed: n, Msg: fmt.Sprintf(format, a...)}
}

// LaterRevocationError is RevokeUsers refusing, before any push, a key with a time in RevokeParams.At that a copy of
// the account JWT it read revokes later than that time, by the key's own entry or the account-wide one.
type LaterRevocationError struct {
	Key string
	// Held is the latest time a copy revokes the key at, Asked the time the call was given for it.
	Held, Asked time.Time
}

func (e *LaterRevocationError) Error() string {
	return fmt.Sprintf("revoke: refusing: a server holds a later revocation of key %s, dated %s, after the time asked for, %s; nothing was pushed",
		e.Key, isoTime(e.Held.Unix()), isoTime(e.Asked.Unix()))
}

// laterRevocation is a LaterRevocationError for the first key of users with a time in at that a record revokes later
// than that time, else nil.
func laterRevocation(records []*jwt.AccountClaims, users []string, at map[string]time.Time) error {
	for _, u := range dedupe(users) {
		asked, ok := at[u]
		if !ok {
			continue
		}
		var held int64
		for _, c := range records {
			if t, ok := revocationOf(c, u); ok {
				held = max(held, t)
			}
		}
		if held > asked.Unix() {
			return &LaterRevocationError{Key: u, Held: time.Unix(held, 0).UTC(), Asked: asked.UTC()}
		}
	}
	return nil
}

// RevokeParams is one revocation of user keys in the account JWT.
type RevokeParams struct {
	Keys     *ctlkeys.Authority
	Resolver Resolver
	// Servers is the number of servers in the deployment (--servers); 0 means not given.
	Servers int
	// LockWait is how long to wait for the key directory lock (default 5s).
	LockWait time.Duration
	// VerifyTries and VerifyWait bound the read-back after the push (defaults 5 and 200ms).
	VerifyTries int
	VerifyWait  time.Duration
	// Now is the revocation time; nil means time.Now. NATS refuses a user JWT issued at or before it.
	Now func() time.Time
	// At is the revocation time per key: a key in At is stamped with its time, a key absent from At with the call's
	// single Now stamp. Every key of At must be in the users of the call and every time must be non-zero.
	//
	// Why (REQ-018): a migrated key is revoked one second before its new credential's issue time, so the old
	// credential is refused while the credential issued after it stays valid. NATS refuses a user JWT issued at or
	// before the revocation time, so one stamp for every key would either leave the old credential valid or revoke
	// the new one.
	At map[string]time.Time
	// Check, when set, runs immediately before the push, after every read: a caller that holds the endpoint's name lock
	// checks it again here (ADR 0058). An error stops the revocation with nothing pushed and is returned as it is.
	Check func(ctx context.Context) error
}

// RevokeResult says what a RevokeUsers call did.
type RevokeResult struct {
	// Revoked are the keys whose revocation this call set or raised (Raised is the subset that had an older one);
	// Already are the keys whose existing revocation already covers now (left as it was).
	Revoked, Already, Raised []string
	// Acked is how many servers acknowledged the update (0 when nothing was pushed).
	Acked int
	// Complete says the acknowledging servers are the whole server set (always true when nothing was pushed).
	Complete bool
	// ByApplied are the servers proved by the account record they apply, ByStored those proved by their stored record
	// (they have not loaded the account), after the write.
	ByApplied, ByStored []string
	// Warning is a neutral line when some servers held an older copy of the account JWT than the one the revocation
	// was built from ("" when all agreed).
	Warning string
}

// RevokeUsers adds a revocation for each user public key to the account JWT, re-signs it with the operator key and
// pushes it to every known server. A key whose revocation is older than its time (p.At[key], else now) is raised to
// it (a JWT issued after the old time would otherwise stay valid); one that already covers now is left as it is. No
// entry is lowered or removed, and the push carries every revocation any copy it read holds (CarryRevocations). For a key with a time in p.At the call is refused before any push (LaterRevocationError)
// when a copy it read, stored or applied, revokes the key later than that time. Every key is validated before any I/O.
func RevokeUsers(ctx context.Context, p RevokeParams, users []string) (RevokeResult, error) {
	var res RevokeResult
	if len(users) == 0 {
		return res, errors.New("revoke: no user keys given")
	}
	for _, u := range users {
		if !nkeys.IsValidPublicUserKey(u) {
			return res, fmt.Errorf("revoke: %q is not a NATS user public key (U, then 55 upper-case base32 characters)", u)
		}
	}
	for k, at := range p.At {
		if at.IsZero() {
			return res, fmt.Errorf("revoke: the revocation time for %q is zero", k)
		}
		found := false
		for _, u := range users {
			if u == k {
				found = true
				break
			}
		}
		if !found {
			return res, fmt.Errorf("revoke: a revocation time was given for %q, which is not one of the keys to revoke", k)
		}
	}
	if p.Servers < 0 {
		return res, fmt.Errorf("revoke: MASH_SERVERS must be a positive number, got %d", p.Servers)
	}
	now := p.Now
	if now == nil {
		now = time.Now
	}
	wait := p.LockWait
	if wait <= 0 {
		wait = defaultLockWait
	}
	err := p.Keys.WriteAccount(wait, func() (err error) {
		res, err = revokeHeld(ctx, p, users, now)
		return err
	})
	return res, err
}

// revokeHeld is RevokeUsers after its checks, under the key directory lock.
func revokeHeld(ctx context.Context, p RevokeParams, users []string, now func() time.Time) (RevokeResult, error) {
	var res RevokeResult
	trust, err := LoadTrust(p.Keys)
	if err != nil {
		return res, fmt.Errorf("revoke: refusing: %w (nothing was changed)", err)
	}
	opKP, _, err := p.Keys.Operator()
	if err != nil {
		return res, err
	}
	defer opKP.Wipe()
	acctKP, acctPub, err := p.Keys.Account()
	if err != nil {
		return res, err
	}
	acctKP.Wipe()
	known, err := knownSigningKeys(p.Keys, acctPub)
	if err != nil {
		return res, fmt.Errorf("revoke: %w (nothing was changed)", err)
	}

	cfgSigner, err := configuredSigningKey(p.Keys)
	if err != nil {
		return res, fmt.Errorf("revoke: %w (nothing was changed)", err)
	}

	set, kerr := p.Resolver.Servers(ctx)
	expect := serverExpect(set, p.Servers)
	if errors.Is(kerr, ErrServerSetRefused) {
		return res, fmt.Errorf("revoke: refusing: %w (nothing was changed)", kerr)
	}
	if !set.Complete(p.Servers) {
		why := set.Why(p.Servers)
		if kerr != nil {
			why = kerr.Error()
		}
		return res, fmt.Errorf("revoke: refusing: %s (nothing was changed)", notCompleteRefusal(why))
	}

	var claims *jwt.AccountClaims
	var token, cur string // cur is the record token was built from
	var applied string    // the record the servers applied just before the push (baseJWT.applied)
	// Every record read in this call, by both lookups of every try: what one of them revokes is kept (ADR 0282).
	var read []*jwt.AccountClaims
	for attempt := 0; ; attempt++ {
		base, err := lookupBase(ctx, p.Resolver, acctPub, trust, expect, set.Servers, "look up the account JWT")
		if err != nil {
			return res, fmt.Errorf("revoke: %w (nothing was changed)", err)
		}
		if base.short != "" {
			return res, fmt.Errorf("revoke: refusing: %s (nothing was changed)", shortRefusal(base.short))
		}
		if err := laterRevocation(base.revoking(), users, p.At); err != nil {
			return res, err
		}
		cur = base.token
		claims = base.claims
		res.Warning = base.warn
		if cur == "" {
			return res, fmt.Errorf("revoke: the resolver has no JWT for the MASH account %s: is the account key in the key store the account of this server? (nothing was changed)", acctPub)
		}
		var unknown []string
		if cfgSigner != "" {
			if _, present := claims.SigningKeys[cfgSigner]; !present {
				w := fmt.Sprintf("the configured signing_key %s is not in the account JWT, so users it signed are refused by the server", cfgSigner)
				if res.Warning != "" {
					res.Warning += "; " + w
				} else {
					res.Warning = w
				}
			}
			if sc, _ := claims.SigningKeys.GetScope(cfgSigner); sc != nil {
				return res, fmt.Errorf("revoke: refusing: the configured signing_key %s is a scoped signing key in the account JWT, nothing was changed", cfgSigner)
			}
		}
		for _, k := range sortedKeys(claims.SigningKeys) {
			sc, _ := claims.SigningKeys.GetScope(k)
			if known[k] && (sc == nil || k != cfgSigner) {
				continue
			}
			if sc == nil {
				// A plain signing key (an operator's own, or the account signing key of another tool) is carried:
				// claims keeps SigningKeys as read, and only Revocations change.
				continue
			}
			if !IsZoneScope(sc) {
				// Another tool's scoped key is carried unchanged like a plain one: only Revocations change.
				continue
			}
			u := unknownKey{key: k, scoped: true}
			if us, ok := sc.(*jwt.UserScope); ok && us != nil {
				u.role = us.Role
			}
			unknown = append(unknown, u.describe())
		}
		if len(unknown) > 0 {
			return res, fmt.Errorf("revoke: refusing: the account JWT carries zone keys of a zone policy from an older release: %s. %s Remove it, then revoke again (nothing was changed)", strings.Join(unknown, "; "), unknownKeyNote)
		}
		res.Revoked, res.Already, res.Raised = nil, nil, nil
		stamp := now()
		// The push replaces every other copy, so it keeps what each of them revokes (ADR 0282). Which keys asked for are
		// revoked already is told from the base as it was: another copy's revocation is not in force before the push.
		before := maps.Clone(claims.Revocations)
		read = append(read, base.revoking()...)
		carried := CarryRevocations(claims, read)
		if claims.Revocations == nil {
			claims.Revocations = jwt.RevocationList{}
		}
		for _, u := range dedupe(users) {
			stamp := stamp
			if at, ok := p.At[u]; ok {
				stamp = at
			}
			old, has := before[RevocationKey(u)]
			// Already only when the record to sign says what the base said: another copy's later time raises it.
			if has && old >= stamp.Unix() && claims.Revocations[RevocationKey(u)] == old {
				res.Already = append(res.Already, u)
				continue
			}
			claims.Revocations.Revoke(u, stamp)
			res.Revoked = append(res.Revoked, u)
			if has {
				res.Raised = append(res.Raised, u)
			}
		}
		if len(res.Revoked) == 0 && !carried {
			// Every key is revoked on the resolver, but an earlier push may have reached only some servers: send the
			// current token again, unchanged (no re-sign), and confirm it like a new revocation.
			token = cur
		} else {
			token, err = claims.Encode(opKP)
			if errors.Is(err, jwt.ErrTokenTooLarge) {
				// The words of the local check, which refused such a record before the library did.
				return res, fmt.Errorf("revoke: refusing: the account record to push fails the local check: the account JWT does not decode with a valid signature: %w (nothing was pushed)", err)
			}
			if err != nil {
				return res, fmt.Errorf("revoke: encode the account JWT: %w (nothing was changed)", err)
			}
		}
		// Someone else may have pushed since the read: compute again from what is there now, once.
		again, err := lookupBase(ctx, p.Resolver, acctPub, trust, expect, set.Servers, "look up the account JWT before the push")
		if err != nil {
			return res, fmt.Errorf("revoke: %w (nothing was pushed)", err)
		}
		if again.short != "" {
			return res, fmt.Errorf("revoke: refusing: %s (nothing was pushed)", shortRefusal(again.short))
		}
		read = append(read, again.revoking()...)
		// The read the push follows: a copy may have changed while the one built from did not.
		if err := laterRevocation(again.revoking(), users, p.At); err != nil {
			return res, err
		}
		applied = again.applied
		if again.token == cur && MissingRevocation(claims, again.revoking()) == "" {
			break
		}
		if attempt == 1 {
			return res, errors.New("revoke: the account JWT changed twice while the revocation was computed: something else is changing it; run the command again (nothing was pushed)")
		}
	}

	// The record is checked here, before any push: only one the operator key or a permitted signing key signed goes out.
	if err := CheckBeforePush(token, acctPub, trust); err != nil {
		return res, fmt.Errorf("revoke: refusing: %w (nothing was pushed)", err)
	}
	if p.Check != nil {
		if err := p.Check(ctx); err != nil {
			return res, err
		}
	}
	acks, why := pushAndCheck(ctx, p.Resolver, token, set.Names)
	res.Acked = len(acks)
	if why != "" {
		return res, notConfirmed(acks, set, p.Servers, "revoke: %s: the update was not acknowledged: %s; running the revoke again is safe", ErrNotConfirmed, why)
	}
	proof, msg := verifyRevoked(ctx, p, acctPub, trust, token, set.Servers)
	res.ByApplied, res.ByStored = proof.ByApplied, proof.ByStored
	// Every server answered OK and still applies the record from before the push: running again changes nothing. That is
	// not always cur: on a rerun cur is the stored copy an earlier push left, which no server applies.
	if msg != "" && len(acks) == len(set.Names) && (KeptPrevious(proof, applied) || KeptPrevious(proof, cur)) {
		err := notConfirmed(acks, set, p.Servers, "revoke: %s: no server applied it, they still apply the record from before. The likely cause: the operator key in the key directory is not one the server trusts. Do not restart a server before the repair: it would load that record and refuse every endpoint of the account. Put the server's operator key back in the key directory, then run again", ErrNotConfirmed)
		var ce *ConfirmError
		if errors.As(err, &ce) {
			ce.Unapplied = true
		}
		return res, err
	}
	if msg != "" {
		return res, notConfirmed(acks, set, p.Servers, "revoke: %s: %d server(s) acknowledged the update but the read-back %s; running the revoke again is safe", ErrNotConfirmed, len(acks), msg)
	}
	res.Complete = set.Complete(p.Servers)
	if !res.Complete {
		why := set.Why(p.Servers)
		if kerr != nil {
			why = kerr.Error()
		}
		return res, notConfirmed(acks, set, p.Servers, "revoke: %s: the server set could not be verified (%s): %d server(s) that replied acknowledged the update, the others may not hold it; running the revoke again is safe", ErrNotConfirmed, why, len(acks))
	}
	return res, nil
}

func dedupe(l []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range l {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// verifyRevoked proves token, the JWT that was pushed (it carries the revocations), on every server of servers
// (readBack): the record each applies, or its stored record where it has not loaded the account. "" is a match.
func verifyRevoked(ctx context.Context, p RevokeParams, acctPub string, trust Trust, token string, servers []ServerRef) (WriteProof, string) {
	return readBack(ctx, p.Resolver, acctPub, trust, servers, p.VerifyTries, p.VerifyWait, token)
}
