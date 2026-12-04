package policyserve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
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
	GroupKey(group string, create bool) (nkeys.KeyPair, error)
	GroupPublics() (map[string]string, error)
	EndpointKey(sender string, create bool) (nkeys.KeyPair, error)
	EndpointPublics() (map[string]string, error)
}

var _ Keys = (*ctlkeys.Authority)(nil)

// Issuer signs and pushes account JWTs for one account with the operator key. It is the Signer of an apply and the
// Revoker the apply and the probe cleanup use. One Issuer is used for one document: Ctx bounds the reads and waits of Sign and SignPrevious (Revoke takes its own).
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
	// Owner is the owner this service applies list sets for. Only the signing keys of its groups ("owner.group") are
	// replaced; the keys of other owners' groups are kept as they are.
	Owner string
	Trust apply.Trust
	// Servers is the declared server count (0 none given).
	Servers int
	// Now gives the time; nil means time.Now.
	Now func() time.Time
	// Limits are the account JWT limits of the servers the signed JWT is checked against; nil means the defaults.
	Limits []listset.ServerLimits

	mu   sync.Mutex
	last int64 // the issue time of the JWT this Issuer made last
	// built maps each JWT Sign returned to the account JWT it was built from, for CheckBeforePush. It is keyed by the
	// token, not "the last Sign", so a check always compares against the read of the very JWT about to be pushed.
	built map[string]*readOf
	// others maps each JWT Sign returned to the other signing keys of the account JWT it was built from (KeysOf).
	others map[string]policyapply.OtherKeys
}

var (
	_ policyapply.Signer  = (*Issuer)(nil)
	_ policyapply.Revoker = (*Issuer)(nil)
	// An Issuer gives Run the other signing keys of the account JWT it built the target from.
	_ policyapply.SignerKeys = (*Issuer)(nil)
	// An Issuer is checked by Run right before the first push of the JWT Sign built (REQ-014).
	_ policyapply.PushChecker = (*Issuer)(nil)
)

// ErrAccountChanged is matched (errors.Is) by the refusal to push an account JWT built from an older read: someone else
// changed the account JWT on the servers after it was read. Nothing was pushed; the command is to be run again.
var ErrAccountChanged = errors.New("the account JWT on the servers changed since it was read")

// AccountChangedError is the error of a compare before push that found a change. Changed names the parts that
// differ, in plain words ("exports", "signing keys", ...).
type AccountChangedError struct{ Changed []string }

// Error says what changed, that nothing was pushed, and to run the command again.
func (e *AccountChangedError) Error() string {
	return fmt.Sprintf("%s (%s changed): nothing was pushed; run the command again", ErrAccountChanged.Error(), strings.Join(e.Changed, ", "))
}

// Is matches ErrAccountChanged.
func (e *AccountChangedError) Is(target error) bool { return target == ErrAccountChanged }

// readOf is what an account JWT looked like when it was read: enough to tell, right before a push, whether the servers
// hold something else now and which part differs.
type readOf struct {
	id    string // the claims hash (jti)
	iat   int64
	parts map[string]string // plain-words part name -> its JSON
	// copies is every server's reply to the claims lookup, sorted: the multiset of copies the servers held. The lookup
	// names no server, so a server's copy is compared as one member of the set.
	copies []string
}

// partNames gives the plain words for the top-level fields of the account claims.
var partNames = map[string]string{
	"signing_keys": "signing keys", "exports": "exports", "imports": "imports", "revocations": "revocations",
	"limits": "limits",
}

// snapshot records ac as it is now. Call it before the claims are changed.
func snapshot(ac *jwt.AccountClaims) *readOf {
	r := &readOf{id: ac.ID, iat: ac.IssuedAt, parts: map[string]string{}}
	raw, err := json.Marshal(ac.Account)
	var m map[string]json.RawMessage
	if err == nil {
		err = json.Unmarshal(raw, &m)
	}
	if err != nil {
		r.parts["settings"] = "unreadable"
		return r
	}
	// In key order: several fields share one part, and map order would make two reads of one JWT differ.
	for _, k := range slices.Sorted(maps.Keys(m)) {
		v := m[k]
		name, ok := partNames[k]
		if !ok {
			name = "other settings"
		}
		r.parts[name] += k + "=" + string(v) + ";"
	}
	r.parts["issuer"] = ac.Issuer
	r.parts["account name"] = ac.Name
	r.parts["expiry"] = fmt.Sprint(ac.Expires)
	return r
}

// changedSince lists, in plain words, the parts in which now differs from r; "issued-at" when only the issue time or
// claims hash moved.
func (r *readOf) changedSince(now *readOf) []string {
	var out []string
	for k, v := range r.parts {
		if now.parts[k] != v {
			out = append(out, k)
		}
	}
	for k := range now.parts {
		if _, had := r.parts[k]; !had {
			out = append(out, k)
		}
	}
	if len(out) == 0 || now.iat != r.iat {
		out = append(out, "issued-at")
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// compare re-reads the account JWT the servers hold and returns an *AccountChangedError (matching ErrAccountChanged)
// when it is not the one r was read from. The claims hash and issue time decide; the parts only name the difference.
func (s *Issuer) compare(ctx context.Context, r *readOf) error {
	copies, err := s.copies(ctx)
	if err != nil {
		return fmt.Errorf("read the account JWT again before pushing: %w", err)
	}
	now, err := s.current(ctx)
	if err != nil {
		return fmt.Errorf("read the account JWT again before pushing: %w", err)
	}
	// Every server's copy must be the one it held when r was read, not only the newest: a lagging server may have taken
	// another tool's update that is newer than its old copy and still older than the newest one.
	if now.ID == r.id && now.IssuedAt == r.iat && slices.Equal(copies, r.copies) {
		return nil
	}
	return &AccountChangedError{Changed: r.changedSince(snapshot(now))}
}

// copies reads what every server holds for the account, one entry per server, sorted.
func (s *Issuer) copies(ctx context.Context) ([]string, error) {
	toks, err := s.Resolver.LookupAll(ctx, s.Account, s.Servers)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(toks)
	slices.Sort(out)
	return out, nil
}

// read records the account JWT the servers hold now: the copy of every server, then the newest verified one. The
// copies are read first, so a change between the two reads shows at the compare instead of being missed.
func (s *Issuer) read(ctx context.Context) (*jwt.AccountClaims, *readOf, error) {
	copies, err := s.copies(ctx)
	if err != nil {
		return nil, nil, err
	}
	base, err := s.current(ctx)
	if err != nil {
		return nil, nil, err
	}
	r := snapshot(base)
	r.copies = copies
	return base, r, nil
}

// CheckBeforePush implements policyapply.PushChecker: it re-reads the account JWT the servers hold and refuses, with an
// error matching ErrAccountChanged, if it differs from the one Sign built tok from. A token Sign did not build is
// refused too. It is called once per JWT, right before its first push.
func (s *Issuer) CheckBeforePush(ctx context.Context, tok string) error {
	s.mu.Lock()
	r, ok := s.built[tok]
	s.mu.Unlock()
	if !ok {
		return errors.New("this account JWT was not built by this issuer: it is not pushed")
	}
	return s.compare(ctx, r)
}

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
	tok, err := ac.Encode(kp)
	if err != nil {
		return "", errors.New("cannot sign the account JWT")
	}
	s.mu.Lock()
	s.last = max(s.last, ac.IssuedAt)
	s.mu.Unlock()
	return tok, nil
}

// current reads the newest account JWT the servers hold, verified against the operator keys; it needs every server.
func (s *Issuer) current(ctx context.Context) (*jwt.AccountClaims, error) {
	return apply.CurrentAccountClaims(ctx, s.Resolver, s.Account, s.Trust, s.Servers)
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

// keptFrom splits the signing keys of base. kept is the other owners' group keys of the key store (group -> public
// key) that base also carries: the ones the next account JWT retains, and the ones the generation read must find. A
// key store key of another owner that base does not carry is in neither. mine are this owner's keys in base, which are
// rebuilt from the list set. nonMash are the scoped signing keys of base that are not an owner group key of the key
// store: another tool's keys, which Sign carries unchanged on every generation, whatever their template (ADR 0204).
func (s *Issuer) keptFrom(base *jwt.AccountClaims) (kept map[string]string, mine, nonMash []string, err error) {
	kept, mine, nonMash, _, err = s.splitKeys(base)
	return
}

// Whether a key is ours is decided by the key store alone: its group keys and its endpoint keys. The owner test applies
// to both; another owner's endpoint key is kept, keyed by its sender name.
//
// splitKeys is keptFrom that also returns plain: every plain (unscoped) signing key of base. A plain key is never
// non-mash: the account's other issuers (the admin and connected users', the configured signing_key) use them, and they
// are carried unchanged. A scoped key that is not an owner group key of the key store is non-mash: it is carried too,
// whatever its template.
func (s *Issuer) splitKeys(base *jwt.AccountClaims) (kept map[string]string, mine, nonMash, plain []string, err error) {
	ours, err := s.Keys.GroupPublics()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("group keys: %w", err)
	}
	eps, err := s.Keys.EndpointPublics()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("endpoint keys: %w", err)
	}
	if s.Owner == "" {
		return nil, nil, nil, nil, errors.New("the issuer has no address prefix: cannot tell which signing keys are its own")
	}
	groupOf := map[string]string{} // public key -> owner group or endpoint
	for g, pub := range ours {
		groupOf[pub] = g
	}
	for e, pub := range eps {
		groupOf[pub] = e
	}
	kept = map[string]string{}
	for _, k := range base.SigningKeys.Keys() {
		sc, _ := base.SigningKeys.GetScope(k)
		if sc == nil {
			plain = append(plain, k)
			continue
		}
		g, held := groupOf[k]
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
// group keys of other owners that the account JWT the servers hold now carries. It maps group to public key and is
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
// unchanged: every scoped key that is not an owner group key of the key store. It maps public key to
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

// Sign builds the account JWT of a generation: the account JWT the servers hold now, with the scoped signing keys
// replaced by one per group of c (the group's key from the key store, role = group, the template compiled from c).
// The other owners' signing keys it carries are kept (see Kept). Everything else in it (limits, exports, revocations,
// the account's own settings) is kept. Plain signing keys and another tool's scoped signing keys (a scoped key that is
// not an owner group key of the key store) are carried unchanged, key and scope, on every generation, the first
// included (ADR 0204). None is refused, whatever its template. This owner's group keys are rebuilt
// from the list set. It implements policyapply.Signer.
func (s *Issuer) Sign(rec listset.Record, c *listset.Compiled) (string, error) {
	return s.sign(c.Owner, len(c.Templates), func() ([]scopeSpec, error) {
		specs := make([]scopeSpec, len(c.Templates))
		for i, tpl := range c.Templates {
			kp, err := s.Keys.GroupKey(tpl.Group, false)
			if err != nil {
				return nil, fmt.Errorf("owner group %s: %w", tpl.Group, err)
			}
			pub, err := kp.PublicKey()
			kp.Wipe()
			if err != nil {
				return nil, fmt.Errorf("owner group %s: %w", tpl.Group, err)
			}
			specs[i] = scopeSpec{pub: pub, role: tpl.Group, perms: tpl.Permissions}
		}
		return specs, nil
	})
}

// SignEndpoints is Sign for a list set compiled per endpoint: one scoped signing key for each endpoint of c (the
// endpoint's key from the key store, role = the sender's address, the full template compiled from the list set). Every
// key of this owner in the account JWT, group keys and endpoint keys, is replaced; everything else is carried as Sign
// carries it.
func (s *Issuer) SignEndpoints(rec listset.Record, c *listset.CompiledEndpoints) (string, error) {
	return s.sign(c.Owner, len(c.Endpoints), func() ([]scopeSpec, error) {
		specs := make([]scopeSpec, len(c.Endpoints))
		for i, ep := range c.Endpoints {
			kp, err := s.Keys.EndpointKey(ep.Sender, false)
			if err != nil {
				return nil, fmt.Errorf("endpoint %s: %w", ep.Sender, err)
			}
			pub, err := kp.PublicKey()
			kp.Wipe()
			if err != nil {
				return nil, fmt.Errorf("endpoint %s: %w", ep.Sender, err)
			}
			specs[i] = scopeSpec{pub: pub, role: ep.Sender, perms: ep.Permissions}
		}
		return specs, nil
	})
}

// scopeSpec is one scoped signing key to add: its public key, its role and its template permissions.
type scopeSpec struct {
	pub, role string
	perms     jwt.Permissions
}

// sign is the part Sign and SignEndpoints share. specs gives the scoped keys of this owner once the account JWT is read.
// The signed JWT is measured against the server limits; one over a limit is refused and nothing is recorded.
func (s *Issuer) sign(owner string, templates int, specs func() ([]scopeSpec, error)) (string, error) {
	base, read, err := s.read(s.Ctx)
	if err != nil {
		return "", fmt.Errorf("read the account JWT: %w", err)
	}
	kept, mine, nonMash, plain, err := s.splitKeys(base)
	if err != nil {
		return "", err
	}
	other := policyapply.OtherKeys{Kept: kept, Foreign: map[string]string{}, Plain: plain}
	for _, k := range nonMash {
		sc, _ := base.SigningKeys.GetScope(k)
		other.Foreign[k] = policyapply.ScopeKey(sc)
	}
	add, err := specs()
	if err != nil {
		return "", err
	}
	for _, k := range mine {
		delete(base.SigningKeys, k) // this owner's: rebuilt below from the list set
	}
	for _, sp := range add {
		sc := jwt.NewUserScope()
		sc.Key = sp.pub
		sc.Role = sp.role
		sc.Template.Permissions = sp.perms
		base.SigningKeys.AddScopedSigner(sc)
	}
	if err := s.waitAfter(s.Ctx, base.IssuedAt); err != nil {
		return "", err
	}
	tok, err := s.encode(base)
	if err != nil {
		return "", err
	}
	if ps := listset.CheckSignedAccount(owner, tok, templates, s.Limits); len(ps) > 0 {
		return "", fmt.Errorf("the signed account JWT is too large: %s", ps[0])
	}
	s.mu.Lock()
	if s.built == nil {
		s.built = map[string]*readOf{}
	}
	s.built[tok] = read
	if s.others == nil {
		s.others = map[string]policyapply.OtherKeys{}
	}
	s.others[tok] = other
	s.mu.Unlock()
	return tok, nil
}

// KeysOf gives the signing keys, other than this owner's, of the account JWT tok was built from: what Kept, Foreign and
// Plain compute, but from the very read Sign built tok from, not from the servers now. It implements
// policyapply.SignerKeys. It fails for a token this Issuer did not build with Sign. The lists are copies.
func (s *Issuer) KeysOf(tok string) (policyapply.OtherKeys, error) {
	s.mu.Lock()
	o, ok := s.others[tok]
	s.mu.Unlock()
	if !ok {
		return policyapply.OtherKeys{}, errors.New("not an account JWT this issuer built: its signing keys are not known")
	}
	out := policyapply.OtherKeys{Kept: map[string]string{}, Foreign: map[string]string{}, Plain: append([]string(nil), o.Plain...)}
	for k, v := range o.Kept {
		out.Kept[k] = v
	}
	for k, v := range o.Foreign {
		out.Foreign[k] = v
	}
	return out, nil
}

// SignPrevious re-signs the previous generation's account JWT with every key in revoked also revoked, and nothing
// else changed. It reads no server. It implements policyapply.Signer. It is not compared before push: a rollback
// re-signs a stored generation to put the servers back on one generation, so a change another writer made since is not
// what it is built from (out of scope of REQ-014).
func (s *Issuer) SignPrevious(prev policyapply.PreviousClaims, revoked []string) (string, error) {
	ac, err := jwt.DecodeAccountClaims(prev.JWT)
	if err != nil {
		return "", fmt.Errorf("the previous account JWT does not decode: %w", err)
	}
	if ac.Subject != s.Account {
		return "", errors.New("the previous account JWT is for another account: it is not re-signed")
	}
	okp, opub, err := s.Keys.Operator()
	if err != nil {
		return "", fmt.Errorf("the operator key: %w", err)
	}
	okp.Wipe()
	if ac.Issuer != opub {
		return "", errors.New("the previous account JWT was not issued by the operator key: it is not re-signed")
	}
	now := time.Now()
	for _, k := range revoked {
		if t, ok := prev.RevokeAt[k]; ok && t.After(now) {
			ac.RevokeAt(k, t)
		} else {
			ac.Revoke(k)
		}
	}
	if err := s.waitAfter(s.Ctx, ac.IssuedAt); err != nil {
		return "", err
	}
	return s.encode(ac)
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
	base, read, err := s.read(ctx)
	if err != nil {
		return "", fmt.Errorf("revoke: read the account JWT: %w", err)
	}
	for _, p := range pubs {
		base.Revoke(p)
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
	// Compare before push (REQ-014): right before the push, read the account JWT again; if someone changed it since
	// base was read, push nothing.
	if err := s.compare(ctx, read); err != nil {
		return "", fmt.Errorf("revoke: %w", err)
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

// GroupSigner signs user JWTs with the owner groups' scoped keys of the key store (policyapply.GroupSigner). It never
// creates a key.
type GroupSigner struct{ Keys Keys }

var _ policyapply.GroupSigner = GroupSigner{}

// SignUser implements policyapply.GroupSigner.
func (g GroupSigner) SignUser(group string, uc *jwt.UserClaims) (string, error) {
	kp, err := g.Keys.GroupKey(group, false)
	if err != nil {
		return "", err
	}
	defer kp.Wipe()
	return uc.Encode(kp)
}
