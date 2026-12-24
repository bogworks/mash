package policyserve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// clockTick is how often waitAfter looks at the clock.
const clockTick = 20 * time.Millisecond

// Keys is the part of the key store the service uses.
type Keys interface {
	Operator() (nkeys.KeyPair, string, error)
	EndpointKey(sender string, create bool) (nkeys.KeyPair, error)
	EndpointPublics() (map[string]string, error)
}

var _ Keys = (*ctlkeys.Authority)(nil)

// Issuer signs and pushes account JWTs for one account with the operator key. It is the Signer of an apply and the
// Revoker the apply and the probe cleanup use. One Issuer is used for one document: Ctx bounds the reads and waits of Sign (Revoke takes its own).
//
// A server keeps the newer of two JWTs and an issue time has a resolution of one second, so every JWT it makes is issued
// in a second later than the previous JWT of the account (waitAfter).
type Issuer struct {
	Ctx     context.Context
	Keys    Keys
	Cluster policyapply.Cluster
	// Resolver reads the account JWT from every server.
	Resolver apply.Resolver
	Account  string
	// Owner is the owner this service applies list sets for. Only the signing keys of its endpoints ("owner.group.name")
	// are replaced; the keys of other owners' endpoints are kept as they are.
	Owner string
	Trust apply.Trust
	// Servers is the declared server count (0 none given).
	Servers int
	// Partial is what the ledger says about a pending generation (nil when none is pending): servers that hold the
	// in-force or the pending record are then a partial apply, not a disagreement (see current).
	Partial *PartialState
	// Now gives the time; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	last    int64              // the issue time of the JWT this Issuer made last
	from    string             // the token of the applied record Sign built from last
	base    *jwt.AccountClaims // a copy of the applied record AddEndpoint built from last, to name a change (Changes)
	mixed   bool               // the last base read took the partial-apply exception
	baseTok string             // the raw token of the base the last current returned
	// found is the records that revoke a key the record made last did not (LostRevocation): the next one carries them.
	found []*jwt.AccountClaims
}

var (
	_ policyapply.Signer        = (*Issuer)(nil)
	_ policyapply.Revoker       = (*Issuer)(nil)
	_ policyapply.BaseReader    = (*Issuer)(nil)
	_ policyapply.MixedBase     = (*Issuer)(nil)
	_ policyapply.EndpointAdder = (*Issuer)(nil)
	_ policyapply.ChangeNamer   = (*Issuer)(nil)
)

func (s *Issuer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// waitAfter waits until the clock is past every issue time in floor and past the last JWT this Issuer made.
func (s *Issuer) waitAfter(ctx context.Context, floor int64) error {
	s.mu.Lock()
	floor = max(floor, s.last)
	s.mu.Unlock()
	for s.now().Unix() <= floor {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(clockTick):
		}
	}
	return nil
}

// encode signs ac with the operator key.
func (s *Issuer) encode(ac *jwt.AccountClaims) (string, error) {
	kp, _, err := s.Keys.Operator()
	if err != nil {
		return "", fmt.Errorf("the operator key: %w", err)
	}
	defer kp.Wipe()
	tok, err := listset.SignAccount(ac, kp)
	if over := (*listset.OverCapError)(nil); errors.As(err, &over) {
		return "", over
	}
	if err != nil {
		return "", errors.New("cannot sign the account JWT")
	}
	s.mu.Lock()
	s.last = max(s.last, ac.IssuedAt)
	s.mu.Unlock()
	return tok, nil
}

// SigningPub is the public key of the account signing key of ks (signing.nk), "" when it has none.
func SigningPub(ks any) (string, error) {
	sk, ok := ks.(interface {
		Signing() (nkeys.KeyPair, string, error)
	})
	if !ok {
		return "", nil
	}
	kp, pub, err := sk.Signing()
	switch {
	case err == nil:
		kp.Wipe()
		return pub, nil
	case errors.Is(err, ctlkeys.ErrNoSigningKey):
		return "", nil
	}
	return "", fmt.Errorf("account signing key: %w", err)
}

// keptFrom splits the signing keys of base. kept is the other owners' endpoint keys of the key store (sender -> public
// key) that base also carries: the ones the next account JWT retains, and the ones the generation read must find. A
// key store key of another owner that base does not carry is in neither. mine are this owner's keys in base, which are
// rebuilt from the list set. nonMash are the scoped signing keys of base that are not an endpoint key of the key
// store: another tool's keys, which Sign carries unchanged on every generation, whatever their template (ADR 0204).
func (s *Issuer) keptFrom(base *jwt.AccountClaims) (kept map[string]string, mine, nonMash []string, err error) {
	kept, mine, nonMash, _, err = s.splitKeys(base)
	return
}

// splitKeys is keptFrom that also returns plain: every plain (unscoped) signing key of base. A plain key is never
// non-mash: the account's other issuers (the admin and connected users', the configured signing_key) use them, and they
// are carried unchanged. A scoped key that is not an endpoint key of the key store is non-mash: it is carried too,
// whatever its template.
func (s *Issuer) splitKeys(base *jwt.AccountClaims) (kept map[string]string, mine, nonMash, plain []string, err error) {
	ours, err := s.Keys.EndpointPublics()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("endpoint keys: %w", err)
	}
	if s.Owner == "" {
		return nil, nil, nil, nil, errors.New("the issuer has no address prefix: cannot tell which signing keys are its own")
	}
	senderOf := map[string]string{} // public key -> endpoint sender
	for e, pub := range ours {
		senderOf[pub] = e
	}
	kept = map[string]string{}
	for _, k := range base.SigningKeys.Keys() {
		sc, _ := base.SigningKeys.GetScope(k)
		if sc == nil {
			plain = append(plain, k)
			continue
		}
		g, held := senderOf[k]
		if _, scoped := sc.(*jwt.UserScope); !scoped || !held {
			nonMash = append(nonMash, k)
			continue
		}
		if strings.HasPrefix(g, s.Owner+".") {
			mine = append(mine, k)
		} else {
			kept[g] = k
		}
	}
	return kept, mine, nonMash, plain, nil
}

// Plain is every plain (unscoped) signing key of the account JWT the servers hold now: the keys that stay beside
// mash's, for the generation and gate checks.
func (s *Issuer) Plain(ctx context.Context) ([]string, error) {
	base, err := s.current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the account JWT: %w", err)
	}
	_, _, _, plain, err := s.splitKeys(base)
	return plain, err
}

// Kept is the scoped signing keys the next account JWT keeps beside this owner's, as Sign retains them: the owner
// endpoint keys of other owners that the account JWT the servers hold now carries. It maps sender to public key and is
// never nil. Another tool's scoped key is carried and is not listed (ADR 0204). generation is
// the one about to be signed; the rule is the same for every generation.
func (s *Issuer) Kept(ctx context.Context, generation uint64) (map[string]string, error) {
	base, err := s.current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the account JWT: %w", err)
	}
	kept, _, _, err := s.keptFrom(base)
	if err != nil {
		return nil, err
	}
	return kept, nil
}

// Foreign is another tool's scoped signing keys of the account JWT the servers hold now, as Sign carries them
// unchanged: every scoped key that is not an endpoint key of the key store. It maps public key to
// policyapply.ScopeKey of its scope (the form of policyapply.Candidate.Foreign) and is never nil. No key is refused, whatever its
// template (ADR 0204).
func (s *Issuer) Foreign(ctx context.Context) (map[string]string, error) {
	base, err := s.current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the account JWT: %w", err)
	}
	_, _, nonMash, err := s.keptFrom(base)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, k := range nonMash {
		sc, _ := base.SigningKeys.GetScope(k)
		out[k] = policyapply.ScopeKey(sc)
	}
	return out, nil
}

// carry adds to ac every revocation of the account that a copy the servers store or apply holds, by the rule and the
// reads of apply.RevokeUsers (ADR 0282, ADR 0283): the write replaces those copies. A copy an unaccepted key signed
// gives its revocations and nothing else. A read that fails, a server set
// that is not complete, or an answer missing from any of its servers, is an error. r is the read ac was built from
// (apply.AtOnce).
func (s *Issuer) carry(ctx context.Context, r apply.Resolver, ac *jwt.AccountClaims) error {
	records, err := apply.RevokingRecords(ctx, r, s.Account, s.Trust, s.Servers)
	if err != nil {
		return err
	}
	apply.CarryRevocations(ac, records)
	s.carryFound(ac)
	return nil
}

// carryFound adds to ac the revocations LostRevocation found missing before.
func (s *Issuer) carryFound(ac *jwt.AccountClaims) {
	s.mu.Lock()
	defer s.mu.Unlock()
	apply.CarryRevocations(ac, s.found)
}

// LostRevocation implements policyapply.BaseReader, by the reads of carry.
func (s *Issuer) LostRevocation(ctx context.Context, tok string) (string, error) {
	return s.lostRevocation(ctx, apply.AtOnce(s.Resolver), tok)
}

func (s *Issuer) lostRevocation(ctx context.Context, r apply.Resolver, tok string) (string, error) {
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return "", errors.New("the record to push does not decode")
	}
	records, err := apply.RevokingRecords(ctx, r, s.Account, s.Trust, s.Servers)
	if err != nil {
		return "", err
	}
	lost := apply.MissingRevocation(ac, records)
	if lost != "" {
		s.mu.Lock()
		s.found = append(s.found, records...)
		s.mu.Unlock()
	}
	return lost, nil
}

// ReadBeforePush implements policyapply.BaseReader. The server set is read first and the records last, so that nothing
// that waits is between them and the push. What current says of the applied record comes before what is wrong with
// the stored copies.
func (s *Issuer) ReadBeforePush(ctx context.Context, tok string) (now, lost string, err error) {
	r := apply.AtOnce(s.Resolver)
	lost, lerr := s.lostRevocation(ctx, r, tok)
	if _, err := s.currentOf(ctx, r); err != nil {
		return "", "", err
	}
	if lerr != nil {
		return "", "", lerr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.baseTok, lost, nil
}

// Sign builds the account JWT of a generation: the account JWT the servers hold now, with the scoped signing keys
// replaced by one per endpoint of c (the endpoint's key from the key store, role = sender, its whole template).
// The other owners' signing keys it carries are kept (see Kept). Everything else in it (limits, exports, revocations,
// the account's own settings) is kept. Plain signing keys and another tool's scoped signing keys (a scoped key that is
// not an endpoint key of the key store) are carried unchanged, key and scope, on every generation, the first
// included (ADR 0204). None is refused, whatever its template. This owner's endpoint keys are rebuilt
// from the list set. It implements policyapply.Signer.
func (s *Issuer) Sign(rec listset.Record, c *listset.Compiled) (string, error) {
	r := apply.AtOnce(s.Resolver)
	base, err := s.currentOf(s.Ctx, r)
	if err != nil {
		return "", fmt.Errorf("read the account JWT: %w", err)
	}
	s.mu.Lock()
	s.from = s.baseTok
	s.mu.Unlock()
	_, mine, _, _, err := s.splitKeys(base)
	if err != nil {
		return "", err
	}
	pubs := make([]string, len(c.Endpoints))
	for i, ep := range c.Endpoints {
		kp, err := s.Keys.EndpointKey(ep.Sender, false)
		if err != nil {
			return "", fmt.Errorf("endpoint %s: %w", ep.Sender, err)
		}
		pubs[i], err = kp.PublicKey()
		kp.Wipe()
		if err != nil {
			return "", fmt.Errorf("endpoint %s: %w", ep.Sender, err)
		}
	}
	for _, k := range mine {
		delete(base.SigningKeys, k) // this owner's: rebuilt below from the list set
	}
	for i, ep := range c.Endpoints {
		sc := jwt.NewUserScope()
		sc.Key = pubs[i]
		sc.Role = ep.Sender
		sc.Template.Permissions = ep.Permissions
		base.SigningKeys.AddScopedSigner(sc)
	}
	if err := s.carry(s.Ctx, r, base); err != nil {
		return "", err
	}
	if err := s.waitAfter(s.Ctx, base.IssuedAt); err != nil {
		return "", err
	}
	return s.encode(base)
}

// AddEndpoint builds the account JWT of an endpoint create: the account record the servers agree on (current), with
// one scoped signing key added for ep (the endpoint's key from the key store, role = ep.Sender, its template). Every
// other key and claim is carried unchanged: plain keys, another tool's scoped keys, this and other owners' endpoint
// keys and the revocations. It never rebuilds another endpoint's key. It sets the applied record SignedFrom reports.
//
// done is true, and tok is the account JWT the servers agree on (it carries the key), when that record already
// carries this exact key with this template: a rerun after a write that was proved, or one that every server now
// agrees on. Nothing is signed and no second key is made. The
// key store must already hold the endpoint's key. A key of the same role under another public key, or this key under
// another template, is an error. It implements policyapply.EndpointAdder.
func (s *Issuer) AddEndpoint(ctx context.Context, ep listset.EndpointTemplate) (tok string, done bool, err error) {
	if s.Owner == "" || !strings.HasPrefix(ep.Sender, s.Owner+".") {
		return "", false, fmt.Errorf("endpoint %q is not an endpoint of owner %q", ep.Sender, s.Owner)
	}
	r := apply.AtOnce(s.Resolver)
	base, err := s.currentOf(ctx, r)
	if err != nil {
		return "", false, fmt.Errorf("read the account JWT: %w", err)
	}
	snap, err := cloneClaims(base)
	if err != nil {
		return "", false, err
	}
	s.mu.Lock()
	s.from, s.base = s.baseTok, snap
	agreed := s.baseTok
	s.mu.Unlock()
	kp, err := s.Keys.EndpointKey(ep.Sender, false)
	if err != nil {
		return "", false, fmt.Errorf("endpoint %s: %w", ep.Sender, err)
	}
	pub, err := kp.PublicKey()
	kp.Wipe()
	if err != nil {
		return "", false, fmt.Errorf("endpoint %s: %w", ep.Sender, err)
	}
	sc := jwt.NewUserScope()
	sc.Key = pub
	sc.Role = ep.Sender
	sc.Template.Permissions = ep.Permissions
	for _, k := range base.SigningKeys.Keys() {
		have, _ := base.SigningKeys.GetScope(k)
		us, ok := have.(*jwt.UserScope)
		switch {
		case k == pub && ok && policyapply.ScopeKey(us) == policyapply.ScopeKey(sc):
			if s.Mixed() {
				return "", false, errors.New("the servers hold different records: the key is not proved on every server, so nothing is written")
			}
			return agreed, true, nil
		case k == pub:
			return "", false, fmt.Errorf("the account already carries the key of endpoint %s with another template", ep.Sender)
		}
	}
	base.SigningKeys.AddScopedSigner(sc)
	if err := s.carry(ctx, r, base); err != nil {
		return "", false, err
	}
	if err := s.waitAfter(ctx, base.IssuedAt); err != nil {
		return "", false, err
	}
	tok, err = s.encode(base)
	return tok, false, err
}

// RemoveEndpoint builds the account JWT of an endpoint delete: the inverse of AddEndpoint. From the account record the
// servers agree on (current), it removes the one scoped signing key of endpoint sender (role = sender and the public key
// committed names, or else the one the key store holds for it) and revokes user, the endpoint's user public key, at time at. A revocation is only ever
// raised: one already at a later time stays. Every other signing key, scope, claim, limit and revocation is carried
// unchanged. It sets the applied record SignedFrom reports.
//
// When committed names keys and the key store's key is one of them, that one is removed; else those of committed are:
// they are what the record in force names for the endpoint. kept are the keys under the endpoint's role that the record
// in force holds when gone: a finished removal left them. gone says the list set in force no longer has the endpoint.
// With neither a stored key nor a committed one only the revocation is added: the caller refuses that for an endpoint
// in force.
//
// done is true, and tok is the account JWT the servers agree on, when none of those keys is in it and user is already
// revoked at any time: the removed signer already kills the credential, so a rerun after a write that was proved, or
// one every server now agrees on, signs nothing. It is not done while that record, or one a server applies or stores,
// lacks a revocation of owed, and every one of owed is in the record it signs. When the keys are gone and no revocation
// exists, only the revocation is added. Another tool's key, whatever its role, is carried unchanged (ADR 0204). A key to
// be removed that is there under another role or with no scope is an error: it would stay trusted.
func (s *Issuer) RemoveEndpoint(ctx context.Context, sender, user string, at time.Time, committed []string, gone bool, kept []string,
	owed policyapply.OwedRevocations) (tok string, done bool, err error) {
	if s.Owner == "" || !strings.HasPrefix(sender, s.Owner+".") {
		return "", false, fmt.Errorf("endpoint %q is not an endpoint of owner %q", sender, s.Owner)
	}
	base, err := s.current(ctx)
	if err != nil {
		return "", false, fmt.Errorf("read the account JWT: %w", err)
	}
	snap, err := cloneClaims(base)
	if err != nil {
		return "", false, err
	}
	s.mu.Lock()
	s.from, s.base = s.baseTok, snap
	agreed := s.baseTok
	s.mu.Unlock()
	// The key store's key, when the record in force names it, is the only one removed: another key under the name, alike
	// or not, is another tool's. When it does not, or the key file is missing, the keys the record names are removed. With
	// neither, as for an endpoint made while the policy switch was off or a rerun of a finished delete, none is removed.
	var pub string // the key store's key, "" when it has none
	id := apply.RevocationKey(user)
	_, userRevoked := base.Revocations[id]
	kp, err := s.Keys.EndpointKey(sender, false)
	switch {
	case errors.Is(err, ctlkeys.ErrNoEndpointKey):
	case err != nil:
		return "", false, fmt.Errorf("endpoint %s: %w", sender, err)
	default:
		pub, err = kp.PublicKey()
		kp.Wipe()
		if err != nil {
			return "", false, fmt.Errorf("endpoint %s: %w", sender, err)
		}
	}
	// An earlier run finished the account write: a key it left and recorded (kept) is another tool's, whatever the key
	// file holds now. One no record holds, as a create leaves when it could not update the record, still goes.
	if gone && userRevoked && slices.Contains(kept, pub) {
		pub = ""
	}
	remove := committed
	if pub != "" && (len(committed) == 0 || slices.Contains(committed, pub)) {
		remove = []string{pub}
	}
	var found []string
	for _, k := range remove {
		scope, ok := base.SigningKeys.GetScope(k)
		if !ok {
			continue
		}
		if us, scoped := scope.(*jwt.UserScope); !scoped || us == nil || us.Role != sender {
			return "", false, fmt.Errorf("the account carries the key of endpoint %s under another role or with no scope, so it would stay trusted: nothing was signed", sender)
		}
		found = append(found, k)
	}
	old, revoked := base.Revocations[id]
	if len(found) == 0 && revoked {
		if s.Mixed() {
			return "", false, errors.New("the servers hold different records: the key is not proved on every server, so nothing is written")
		}
		// user counts as revoked at any time; the other revocations owed are asked for as RevokeUsers asks.
		lacks := func(c *jwt.AccountClaims) bool {
			missing := owed.Missing(c)
			if _, has := c.Revocations[id]; has {
				delete(missing, id)
			}
			return len(missing) > 0
		}
		// A server may store another record than the one it applies, and loads the stored one when it restarts.
		records, err := apply.RevokingRecords(ctx, apply.AtOnce(s.Resolver), s.Account, s.Trust, s.Servers)
		if err != nil {
			return "", false, fmt.Errorf("read the account JWT every server stores: %w", err)
		}
		if !lacks(base) && !slices.ContainsFunc(records, lacks) {
			return agreed, true, nil
		}
	}
	for _, k := range found {
		delete(base.SigningKeys, k)
	}
	if !revoked || old < at.Unix() {
		if base.Revocations == nil {
			base.Revocations = jwt.RevocationList{}
		}
		base.Revocations.Revoke(user, at)
	}
	s.carryFound(base)
	owed.AddTo(base)
	if err := s.waitAfter(ctx, base.IssuedAt); err != nil {
		return "", false, err
	}
	tok, err = s.encode(base)
	return tok, false, err
}

// RevokeUsers builds the account JWT of a reissue under a policy: RemoveEndpoint without removing the signing key. From
// the account record the servers agree on (current), it revokes users, public user keys of the endpoint, at time at,
// and carries every other signing key, scope, claim, limit and revocation unchanged. The endpoint's scoped key (role =
// sender and the public key the key store holds for it) must be in the account: an endpoint that was never migrated
// has none, and its reissue is refused. So is one whose key is there under another role or with no scope: the new
// credential would not have the endpoint's rights. With keysOnly no credential follows, so the scoped key is not looked
// at: a deleted endpoint has none. Another tool's key, whatever its role, is carried unchanged (ADR 0204). It sets the
// applied record SignedFrom reports.
//
// done is true, and tok is the account JWT the servers agree on, only when every one of users is already revoked at a
// time at or after at, in that record and in every copy the servers store, and none of them lacks a revocation of
// owed: a revocation covers only credentials issued up to its time, so an older one (a migrated key carries one) is
// raised to at and pushed, and a later one is never lowered. Every one of owed is in the record it signs. A rerun after
// a proved push has a later at, so it pushes the raised revocation again: the same key entry, no growth.
func (s *Issuer) RevokeUsers(ctx context.Context, sender string, users []string, at time.Time, keysOnly bool,
	owed policyapply.OwedRevocations) (tok string, done bool, err error) {
	if s.Owner == "" || !strings.HasPrefix(sender, s.Owner+".") {
		return "", false, fmt.Errorf("endpoint %q is not an endpoint of owner %q", sender, s.Owner)
	}
	base, err := s.current(ctx)
	if err != nil {
		return "", false, fmt.Errorf("read the account JWT: %w", err)
	}
	snap, err := cloneClaims(base)
	if err != nil {
		return "", false, err
	}
	s.mu.Lock()
	s.from, s.base = s.baseTok, snap
	agreed := s.baseTok
	s.mu.Unlock()
	if !keysOnly {
		if err := s.scopedKeyIn(base, sender); err != nil {
			return "", false, err
		}
	}
	lacks := func(c *jwt.AccountClaims) bool { return !revokesAll(c, users, at) || len(owed.Missing(c)) > 0 }
	if !lacks(base) {
		if s.Mixed() {
			return "", false, errors.New("the servers hold different records: the key is not proved on every server, so nothing is written")
		}
		// A server may store another record than the one it applies, and loads the stored one when it restarts.
		records, err := apply.RevokingRecords(ctx, apply.AtOnce(s.Resolver), s.Account, s.Trust, s.Servers)
		if err != nil {
			return "", false, fmt.Errorf("read the account JWT every server stores: %w", err)
		}
		if !slices.ContainsFunc(records, lacks) {
			return agreed, true, nil
		}
	}
	if base.Revocations == nil {
		base.Revocations = jwt.RevocationList{}
	}
	for _, u := range users {
		base.Revocations.Revoke(u, at) // never lowers a later one
	}
	s.carryFound(base)
	owed.AddTo(base)
	if err := s.waitAfter(ctx, base.IssuedAt); err != nil {
		return "", false, err
	}
	tok, err = s.encode(base)
	return tok, false, err
}

// revokesAll reports whether ac revokes every one of users at or after at.
func revokesAll(ac *jwt.AccountClaims, users []string, at time.Time) bool {
	return !slices.ContainsFunc(users, func(u string) bool {
		ts, revoked := ac.Revocations[apply.RevocationKey(u)]
		return !revoked || ts < at.Unix()
	})
}

// scopedKeyIn is nil when base carries the key store's key of endpoint sender as that endpoint's scoped key.
func (s *Issuer) scopedKeyIn(base *jwt.AccountClaims, sender string) error {
	kp, err := s.Keys.EndpointKey(sender, false)
	if err != nil {
		return fmt.Errorf("endpoint %s: %w", sender, err)
	}
	pub, err := kp.PublicKey()
	kp.Wipe()
	if err != nil {
		return fmt.Errorf("endpoint %s: %w", sender, err)
	}
	scope, ok := base.SigningKeys.GetScope(pub)
	if !ok {
		return fmt.Errorf("endpoint %s has no scoped key in the account", sender)
	}
	if us, scoped := scope.(*jwt.UserScope); !scoped || us == nil || us.Role != sender {
		return fmt.Errorf("the account carries the key of endpoint %s under another role or with no scope: nothing was signed", sender)
	}
	return nil
}

// cloneClaims copies ac through its JSON form.
func cloneClaims(ac *jwt.AccountClaims) (*jwt.AccountClaims, error) {
	b, err := json.Marshal(ac)
	if err != nil {
		return nil, fmt.Errorf("copy the account record: %w", err)
	}
	out := &jwt.AccountClaims{}
	if err := json.Unmarshal(b, out); err != nil {
		return nil, fmt.Errorf("copy the account record: %w", err)
	}
	return out, nil
}

// Changes names the parts of the account record that differ between the one AddEndpoint built from and the one the
// servers apply now (apply.ChangedParts), nil when they are the same record. It implements policyapply.ChangeNamer.
func (s *Issuer) Changes(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	old := s.base
	s.mu.Unlock()
	if old == nil {
		return nil, errors.New("no account record was read")
	}
	now, err := s.current(ctx)
	if err != nil {
		return nil, err
	}
	return apply.ChangedParts(old, now), nil
}

// Revoke adds the user keys to the revocation list of the account JWT the servers hold, signs it with the operator
// key and pushes it to every server; every server of the complete set must acknowledge it. It returns the JWT pushed.
// It implements policyapply.Revoker.
func (s *Issuer) Revoke(ctx context.Context, pubs []string) (string, error) {
	for _, p := range pubs {
		if !nkeys.IsValidPublicUserKey(p) {
			return "", errors.New("revoke: not a user public key")
		}
	}
	r := apply.AtOnce(s.Resolver)
	base, err := s.currentOf(ctx, r)
	if err != nil {
		return "", fmt.Errorf("revoke: read the account JWT: %w", err)
	}
	s.mu.Lock()
	from := s.baseTok
	s.mu.Unlock()
	for _, p := range pubs {
		base.Revoke(p)
	}
	if err := s.carry(ctx, r, base); err != nil {
		return "", fmt.Errorf("revoke: %w", err)
	}
	if err := s.waitAfter(ctx, base.IssuedAt); err != nil {
		return "", err
	}
	tok, err := s.encode(base)
	if err != nil {
		return "", err
	}
	set, err := s.Cluster.Servers(ctx)
	if err != nil {
		return "", fmt.Errorf("revoke: server set: %w", err)
	}
	if !set.Complete(s.Servers) {
		return "", fmt.Errorf("revoke: %s", set.Why(s.Servers))
	}
	// The push replaces the whole record: one that changed since it was read is not overwritten.
	now, lost, err := s.ReadBeforePush(ctx, tok)
	if err != nil {
		return "", fmt.Errorf("revoke: read the account record again before the push: %w (nothing was pushed)", err)
	}
	if now != from {
		return "", errors.New("revoke: the account record changed after it was read: nothing was pushed; run again")
	}
	if lost != "" {
		return "", fmt.Errorf("revoke: %w", &policyapply.LostRevocationError{Key: lost})
	}
	acks, err := s.Cluster.Push(ctx, tok, set.Names)
	if err != nil {
		return "", fmt.Errorf("revoke: push: %w", err)
	}
	got := map[string]bool{}
	for _, a := range acks {
		if !a.OK() {
			return "", fmt.Errorf("revoke: server %.64s refused the update (code %d)", a.Server, a.Code)
		}
		got[a.Server] = true
	}
	for _, n := range set.Names {
		if !got[n] {
			return "", fmt.Errorf("revoke: server %.64s did not acknowledge the update", n)
		}
	}
	return tok, nil
}

// EndpointSigner signs user JWTs with the endpoints' scoped keys of the key store (policyapply.EndpointSigner). It never
// creates a key.
type EndpointSigner struct{ Keys Keys }

var _ policyapply.EndpointSigner = EndpointSigner{}

// SignUser implements policyapply.EndpointSigner.
func (g EndpointSigner) SignUser(sender string, uc *jwt.UserClaims) (string, error) {
	kp, err := g.Keys.EndpointKey(sender, false)
	if err != nil {
		return "", err
	}
	defer kp.Wipe()
	return uc.Encode(kp)
}

// SignedFrom is the token of the applied record the last Sign built from. It implements policyapply.BaseReader.
func (s *Issuer) SignedFrom() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.from
}

// AppliedNow reads the applied record the servers report now, by the rule of the base of a write (current), and
// returns its token. It implements policyapply.BaseReader.
func (s *Issuer) AppliedNow(ctx context.Context) (string, error) {
	if _, err := s.current(ctx); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.baseTok, nil
}
