package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// CreateMovedError: the generation in force is not the one the caller read before it started (another apply ran in
// between). Nothing was written.
type CreateMovedError struct{ Expected, Now uint64 }

func (e *CreateMovedError) Error() string {
	return fmt.Sprintf("generation %d was applied by another run (this create was made under generation %d)", e.Now, e.Expected)
}

// CreatePendingError: a generation is pending (pushed, not proved on every server), so an endpoint cannot be created
// until it is finished. Nothing was written.
type CreatePendingError struct{ Generation uint64 }

func (e *CreatePendingError) Error() string {
	return fmt.Sprintf("generation %d is pending: it is not on every server yet", e.Generation)
}

// CreateSizeError is a *policyapply.EndpointSizeError with the account JWT limit (the smallest of the servers', in
// bytes) the StopMessage names. errors.As finds the wrapped error.
type CreateSizeError struct {
	*policyapply.EndpointSizeError
	Limit int
}

func (e *CreateSizeError) Unwrap() error { return e.EndpointSizeError }

// CreateMayBeWrittenError wraps a failure that came after the push may have reached a server, so the key may be on the
// account. errors.As finds the wrapped error.
type CreateMayBeWrittenError struct{ Err error }

func (e *CreateMayBeWrittenError) Error() string { return e.Err.Error() }
func (e *CreateMayBeWrittenError) Unwrap() error { return e.Err }

// CreateKeyError: the endpoint is in force, and the key store does not hold the scoped key the record in force names
// for it: the key is Missing, or it is another one. Nothing was written; a create never makes a second key.
type CreateKeyError struct {
	Sender  string
	Missing bool
}

func (e *CreateKeyError) Error() string {
	if e.Missing {
		return "its scoped key is not in the key store"
	}
	return "its scoped key is not the one the policy in force names"
}

// CreateRecordError: the account record the servers hold no longer has what mash put in it: the scopes of the endpoints
// in force, or the revocations of user keys mash issued. Differs has a line for each. Nothing was written.
type CreateRecordError struct {
	Differs []string
	// OnlyRevocations says that every difference is a lost revocation, which a reissue or a delete puts back.
	OnlyRevocations bool
}

func (e *CreateRecordError) Error() string {
	return "the servers' account record is not as mash left it: " + strings.Join(e.Differs, "; ")
}

// CreateFinishError wraps what the finish function of CreateEndpoint returned, so that a caller tells a failure of its
// own part (the credential, the directory record) from a failure of the account write. errors.As finds the wrapped error.
type CreateFinishError struct{ Err error }

func (e *CreateFinishError) Error() string { return e.Err.Error() }
func (e *CreateFinishError) Unwrap() error { return e.Err }

// CreateEndpointResult is what CreateEndpoint did. The credential is signed by the caller with Scoped.
type CreateEndpointResult struct {
	// Scoped loads the endpoint's scoped signing key pair from the key store. The caller owns each pair it returns and
	// wipes it.
	Scoped func(ctx context.Context) (nkeys.KeyPair, error)
	// Generation is the generation in force; a create changes the record at the same generation.
	Generation int
	// Proved is the number of servers proved to apply the account record, and Servers the number of servers asked.
	Proved, Servers int
	// ByApplied and ByStored name the servers proved by the record they apply and by the record they store.
	ByApplied, ByStored []string
	// Done is true when the account already carried the endpoint's key (a rerun): nothing was pushed.
	Done bool
	// Warnings are the lines to print after the join-file lines, each as printed ("warning: ..." or "hint: ...").
	Warnings []string
}

// createKeys is the part of the key store a create uses.
type createKeys interface {
	EndpointKey(sender string, create bool) (nkeys.KeyPair, error)
	accountWriter
}

// accountWriter runs a write of the account JWT under the key-store lock, which every command writing it takes
// (ctlkeys.Authority.WriteAccount).
type accountWriter interface {
	WriteAccount(wait time.Duration, write func() error) error
}

// keyLockWait is how long a create or a delete waits for the key-store lock, as long as a revocation waits for it.
const keyLockWait = 5 * time.Second

// createDeps are the parts createEndpoint needs, so that it runs without servers in a test.
type createDeps struct {
	Ledger  policyapply.ReceivedLedger
	Keys    createKeys
	Issued  policyapply.IssuedKeys
	Adder   policyapply.EndpointAdder
	Cluster policyapply.Cluster
	Owner   string
	Account string
	Trust   apply.Trust
	Limits  []listset.ServerLimits
	Servers int
	URLs    map[string]string // server name -> client URL, for the rows of a partial write
}

// CreateEndpoint adds the endpoint addr to the account of the policy in force, as REQ-010 says: it takes the ledger
// lock, checks that gen is still in force and that no generation is pending, lowers the file in force again with the
// new endpoint, makes (or finds) its scoped key, writes the key and template in one operator-signed push proved on
// every server, and replaces the record in force at the same generation. It never signs the credential: the caller
// does that with Scoped, in finish: finish runs under the ledger lock, after the record in force is replaced and before
// the lock is released, so that the credential and the directory record exist before a policy apply can run and lower
// the new endpoint. It is not called when the write did not finish; an error from it comes back as a *CreateFinishError
// with the result. A nil finish does nothing. Errors: *CreateMovedError, *CreatePendingError, policyapply.ErrNoReceivedInForce,
// *listset.TemplateChangeError, *CreateRecordError, *CreateSizeError, *policyapply.PartialWriteError, *CreateMayBeWrittenError.
// The key-store lock is taken after the ledger lock and held across the account write.
func (s *Session) CreateEndpoint(ctx context.Context, addr string, gen uint64, finish func(context.Context, CreateEndpointResult) error) (CreateEndpointResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.iss.Ctx = ctx
	return createEndpoint(ctx, createDeps{
		Ledger: s.ledger, Keys: s.ks, Issued: s.adm, Adder: s.iss, Cluster: s.cl, Owner: s.cfg.Owner, Account: s.account,
		Trust: s.trust, Limits: s.limits, Servers: s.servers, URLs: s.urls,
	}, addr, gen, finish)
}

// listed is the addresses of the owner's endpoints in the directory.
func (s *Session) listed(ctx context.Context) ([]string, error) {
	recs, _, err := s.adm.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range recs {
		if r.Owner != s.cfg.Owner {
			continue
		}
		if a, err := r.Address(); err == nil {
			out = append(out, a.String())
		}
	}
	return out, nil
}

func createEndpoint(ctx context.Context, d createDeps, sender string, gen uint64, finish func(context.Context, CreateEndpointResult) error) (CreateEndpointResult, error) {
	unlock, err := d.Ledger.Lock(ctx)
	if err != nil {
		return CreateEndpointResult{}, fmt.Errorf("take the policy lock: %w", err)
	}
	defer unlock()

	cur, err := d.Ledger.InForce()
	if err != nil {
		return CreateEndpointResult{}, err
	}
	if cur.Generation != gen {
		return CreateEndpointResult{}, &CreateMovedError{Expected: gen, Now: cur.Generation}
	}
	if gen == 0 || gen > math.MaxInt {
		return CreateEndpointResult{}, fmt.Errorf("no policy is in force (generation %d)", gen)
	}
	if pend, ok, err := d.Ledger.Pending(); err != nil {
		return CreateEndpointResult{}, err
	} else if ok && pend.Generation > cur.Generation {
		return CreateEndpointResult{}, &CreatePendingError{Generation: pend.Generation}
	}
	rcv, err := d.Ledger.InForceReceived()
	if err != nil {
		return CreateEndpointResult{}, err
	}
	gf, err := listset.DecodeGroups(rcv)
	if err != nil {
		return CreateEndpointResult{}, fmt.Errorf("the policy file in force does not decode: %w", err)
	}
	inLS, ok, err := d.Ledger.InForceListSet()
	if err != nil {
		return CreateEndpointResult{}, err
	}
	if !ok {
		return CreateEndpointResult{}, fmt.Errorf("%w: generation %d", policyapply.ErrNoInForceListSet, gen)
	}
	inC, err := listset.Compile(inLS)
	if err != nil {
		return CreateEndpointResult{}, fmt.Errorf("compile the list set in force (generation %d): %w", gen, err)
	}
	// A rerun: the template is already in force (the write was proved and the record replaced, and only the credential
	// is left). Otherwise the endpoint joins the endpoints in force, and no other: one that only the directory lists has
	// no scoped key here, so it stays as it is until the next apply.
	var others []string
	for _, e := range inC.Endpoints {
		if e.Sender != sender {
			others = append(others, e.Sender)
		}
	}
	var (
		tpl     listset.EndpointTemplate
		next    *listset.Compiled
		nextLS  listset.ListSet
		inForce bool
	)
	for _, e := range inC.Endpoints {
		if e.Sender == sender {
			tpl, next, nextLS, inForce = e, inC, inLS, true
		}
	}
	if !inForce {
		j, err := listset.EndpointJoin(gf, others, sender, inC)
		if err != nil {
			return CreateEndpointResult{}, err
		}
		tpl, next, nextLS = j.Template, j.Next, j.ListSet
		nextLS.Base = inLS.Base // the same generation: the base it was stored at
	}
	all := append(slices.Clone(others), sender)

	if inForce {
		if err := CommittedKey(d.Ledger, d.Keys, sender); err != nil {
			return CreateEndpointResult{}, err
		}
	} else {
		kp, err := d.Keys.EndpointKey(sender, true) // never overwrites: a rerun gets the same key
		if err != nil {
			return CreateEndpointResult{}, fmt.Errorf("the scoped key of %s: %w", sender, err)
		}
		kp.Wipe()
	}

	newRec := func() listset.Record {
		rec := cur
		rec.Content = listset.DigestListSet(nextLS)
		rec.Signed = listset.DigestCompiled(next)
		return rec
	}
	// The account is read, written and proved under the key-store lock, so that no revocation is written in between.
	// Lock order: the ledger lock, then this one.
	var w policyapply.EndpointWritten
	err = d.Keys.WriteAccount(keyLockWait, func() (err error) {
		w, err = policyapply.WriteEndpoint(ctx, policyapply.WriteEndpointInput{
			Cluster: d.Cluster, Issuer: d.Adder, Endpoint: tpl, Owner: d.Owner, Account: d.Account, Trust: d.Trust,
			Limits: d.Limits, Servers: d.Servers, BeforeCompare: d.Ledger.CheckLease,
			CheckBase: func(base string) error { return committedRecord(ctx, d.Ledger, d.Keys, d.Issued, inC, base) },
			// The record that follows the push must fit the ledger: refuse before the servers hold the new key.
			BeforePush: func(tok string) error {
				return d.Ledger.CheckReplaceSize(newRec(), policyapply.InForceDetail{JWT: tok, ListSet: &nextLS, Received: rcv})
			},
		})
		return err
	})
	if err != nil {
		var se *policyapply.EndpointSizeError
		if errors.As(err, &se) {
			return CreateEndpointResult{}, &CreateSizeError{EndpointSizeError: se, Limit: accountLimit(d.Limits)}
		}
		var pe *policyapply.PartialWriteError
		if errors.As(err, &pe) && pe.URLs == nil {
			pe.URLs = d.URLs
		}
		if w.Token != "" {
			err = &CreateMayBeWrittenError{Err: err}
		}
		return CreateEndpointResult{}, err
	}

	// w.Token is the record pushed, or, on a rerun (Done), the one the servers agree on: it carries the key. When the
	// template is already in force the record in force is kept, and so is its JWT.
	acct := w.Token
	if inForce {
		if acct, err = d.Ledger.InForceJWT(); err != nil {
			return CreateEndpointResult{}, &CreateMayBeWrittenError{Err: err}
		}
	}
	// An endpoint in force has its key on the servers (committedRecord), so nothing was pushed for it.
	if !inForce {
		if err := d.Ledger.ReplaceInForce(ctx, gen, newRec(), policyapply.InForceDetail{JWT: acct, ListSet: &nextLS, Received: rcv}); err != nil {
			return CreateEndpointResult{}, &CreateMayBeWrittenError{Err: fmt.Errorf("the account was written but the policy record was not updated: %w", err)}
		}
	}

	res := CreateEndpointResult{
		Scoped:     func(context.Context) (nkeys.KeyPair, error) { return d.Keys.EndpointKey(sender, false) },
		Generation: int(gen), Proved: w.Proved, Servers: d.Servers, Done: w.Done,
		ByApplied: w.ByApplied, ByStored: w.ByStored,
		Warnings: createWarnings(gf, all, sender, next, acct, d.Owner, d.Limits),
	}
	if res.Servers == 0 {
		res.Proved = res.Servers
	}
	if finish != nil {
		// finish issues the credential: not after another run may have taken the policy lock.
		if err := d.Ledger.CheckLease(ctx); err != nil {
			return CreateEndpointResult{}, &CreateMayBeWrittenError{Err: fmt.Errorf("no credential was issued: %w", err)}
		}
		if err := finish(ctx, res); err != nil {
			return res, &CreateFinishError{Err: err}
		}
	}
	return res, nil
}

// committedRecord is nil when base, the account record the servers hold, has the scoped key of every endpoint in force
// with the settings the record in force gives it, and every revocation mash made. A create writes on top of base, so it
// refuses one that lost any of them.
func committedRecord(ctx context.Context, ledger policyapply.ReceivedLedger, keyStore createKeys, record policyapply.IssuedKeys,
	inForce *listset.Compiled, base string) error {
	want, have, differs, err := scopedKeyChanges(ledger, keyStore, inForce, base, "", "")
	if err != nil {
		return err
	}
	// The revocations of the user keys mash issued, by the rule apply uses too.
	own, err := policyapply.ReadOwnKeys(ctx, record)
	if err != nil {
		return err
	}
	lost := append(own.Lost(have, want), own.Unrevoked(have)...)
	slices.Sort(lost)
	only := len(differs) == 0
	for _, k := range slices.Compact(lost) {
		differs = append(differs, fmt.Sprintf("user key %.8s...: the revocation is gone or dated earlier", k))
	}
	if len(differs) > 0 {
		return &CreateRecordError{Differs: differs, OnlyRevocations: only}
	}
	return nil
}

// committedScopedKeys is committedRecord for a reissue and a delete, which look at the scoped keys alone: a lost
// revocation is put back by their own write. removed is the endpoint a delete removes and user its user key: its scoped
// key may be gone when that key is revoked, as an earlier run of the delete leaves it.
func committedScopedKeys(ledger policyapply.ReceivedLedger, keyStore createKeys, inForce *listset.Compiled,
	base, removed, user string) error {
	_, _, differs, err := scopedKeyChanges(ledger, keyStore, inForce, base, removed, user)
	if err == nil && len(differs) > 0 {
		return &CreateRecordError{Differs: differs}
	}
	return err
}

// scopedKeyChanges decodes the record in force (want) and base (have) and names the scoped keys of the endpoints in
// force that base lost or changed.
func scopedKeyChanges(ledger policyapply.ReceivedLedger, keyStore createKeys, inForce *listset.Compiled,
	base, removed, user string) (*jwt.AccountClaims, *jwt.AccountClaims, []string, error) {
	tok, err := ledger.InForceJWT()
	if err != nil {
		return nil, nil, nil, err
	}
	want, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the account record in force does not decode: %w", err)
	}
	have, err := jwt.DecodeAccountClaims(base)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the account record the servers hold does not decode: %w", err)
	}
	var differs []string
	for _, e := range inForce.Endpoints {
		var keys []string // the committed scoped keys under the endpoint's role
		for _, k := range want.SigningKeys.Keys() {
			sc, _ := want.SigningKeys.GetScope(k)
			if us, ok := sc.(*jwt.UserScope); ok && us.Role == e.Sender {
				keys = append(keys, k)
			}
		}
		// Where one of them is the key store's, it is mash's, and another under the same role is another tool's.
		kp, err := keyStore.EndpointKey(e.Sender, false)
		switch {
		case errors.Is(err, ctlkeys.ErrNoEndpointKey):
		case err != nil:
			return nil, nil, nil, fmt.Errorf("the scoped key of %s: %w", e.Sender, err)
		default:
			pub, err := kp.PublicKey()
			kp.Wipe()
			if err != nil {
				return nil, nil, nil, fmt.Errorf("the scoped key of %s: %w", e.Sender, err)
			}
			if slices.Contains(keys, pub) {
				keys = []string{pub}
			}
		}
		for _, k := range keys {
			committed, _ := want.SigningKeys.GetScope(k)
			switch held, ok := have.SigningKeys.GetScope(k); {
			case !ok:
				if _, revoked := have.Revocations[apply.RevocationKey(user)]; revoked && e.Sender == removed {
					continue
				}
				differs = append(differs, e.Sender+": its scoped key is missing")
			case policyapply.ScopeKey(held) != policyapply.ScopeKey(committed):
				differs = append(differs, e.Sender+": its scoped key has other settings")
			}
		}
	}
	return want, have, differs, nil
}

// putBackCount is how many revocations the write adds or raises in signedFrom, the agreed record, besides those of
// users, the keys the write revokes.
func putBackCount(signedFrom string, owed policyapply.OwedRevocations, users []string) (int, error) {
	ac, err := jwt.DecodeAccountClaims(signedFrom)
	if err != nil {
		return 0, fmt.Errorf("the account record the servers hold does not decode: %w", err)
	}
	missing := owed.Missing(ac)
	for _, u := range users {
		delete(missing, apply.RevocationKey(u))
	}
	return len(missing), nil
}

// CommittedKey is nil when the key store holds the scoped key of sender that the account record in force names, and a
// *CreateKeyError when it holds none or another.
func CommittedKey(ledger policyapply.ReceivedLedger, keys interface {
	EndpointKey(sender string, create bool) (nkeys.KeyPair, error)
}, sender string) error {
	kp, err := keys.EndpointKey(sender, false)
	if errors.Is(err, ctlkeys.ErrNoEndpointKey) {
		return &CreateKeyError{Sender: sender, Missing: true}
	}
	if err != nil {
		return fmt.Errorf("the scoped key of %s: %w", sender, err)
	}
	defer kp.Wipe()
	pub, err := kp.PublicKey()
	if err != nil {
		return fmt.Errorf("the scoped key of %s: %w", sender, err)
	}
	tok, err := ledger.InForceJWT()
	if err != nil {
		return err
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return fmt.Errorf("the account record in force does not decode: %w", err)
	}
	scope, _ := ac.SigningKeys.GetScope(pub)
	if us, ok := scope.(*jwt.UserScope); !ok || us.Role != sender {
		return &CreateKeyError{Sender: sender}
	}
	return nil
}

// createWarnings are the two warnings of 3b: the new endpoint's group is in no rule (REQ-007, AT-007), with the hint
// that names a rule to add, and the account is within 10% of its size ceiling (REQ-019).
func createWarnings(gf listset.GroupFile, all []string, sender string, next *listset.Compiled, acct, owner string, limits []listset.ServerLimits) []string {
	var out []string
	parts := strings.Split(sender, ".")
	for _, u := range listset.UncoveredGroups(gf, all) {
		if len(parts) == 3 && u.Group == parts[1] {
			other := ""
			for _, e := range all {
				if p := strings.Split(e, "."); len(p) == 3 && p[1] != u.Group && (other == "" || p[1] < other) {
					other = p[1]
				}
			}
			out = append(out, u.CreateWarning(sender), u.CreateHint(other))
		}
	}
	revs := 0
	if c, err := jwt.DecodeAccountClaims(acct); err == nil {
		revs = len(c.Revocations)
	}
	if es, err := listset.MeasureEndpoints(next, revs, accountLimit(limits)); err == nil {
		// The signed record also carries what the estimate does not know of, such as another tool's keys.
		if extra := len(acct) - es.AccountBytes; extra > 0 && es.AvgPerEndpoint > 0 {
			es.AccountBytes = len(acct)
			es.Ceiling = es.Endpoints + max(es.Limit-len(acct), 0)/es.AvgPerEndpoint
		}
		if w, ok := es.FullWarning(owner); ok {
			out = append(out, w)
		}
	}
	return out
}

// accountLimit is the smallest account JWT limit of the servers, as policy plan counts it (a zero or too large limit is
// the default).
func accountLimit(servers []listset.ServerLimits) int {
	lim := 0
	for _, s := range servers {
		l := s.MaxAccountJWT
		if l <= 0 || l > listset.DefaultMaxAccountJWT {
			l = listset.DefaultMaxAccountJWT
		}
		if lim == 0 || l < lim {
			lim = l
		}
	}
	if lim == 0 {
		lim = listset.DefaultMaxAccountJWT
	}
	return lim
}
