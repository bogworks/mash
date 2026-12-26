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

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policyserve"
)

var _ policyapply.EndpointRemover = (*policyserve.Issuer)(nil)

// DeleteEndpointResult is what the account write of an endpoint delete did.
type DeleteEndpointResult struct {
	// Proved is the number of servers proved to apply the account record, and Servers the number of servers asked.
	Proved, Servers int
	// ByApplied and ByStored name the servers proved by the record they apply and by the record they store.
	ByApplied, ByStored []string
	// Done is true when the account already lacked the endpoint's key (a rerun): nothing was pushed.
	Done bool
	// Generation is the generation in force; a delete changes the record at the same generation.
	Generation int
	// PutBack is how many lost revocations of other keys the write put back; 0 when Done.
	PutBack int
}

// DeleteWriteFunc removes the endpoint's scoped key and user key from the account of the policy in force, in one
// operator-signed push proved on every server, and replaces the record in force at the same generation. users are the
// endpoint's user key, first, and the earlier ones a server accepts again, all revoked in that push, and at is the time
// of the removal. The push also puts back every revocation mash made that the account lost. Errors are those of
// DeleteEndpoint.
type DeleteWriteFunc func(ctx context.Context, users []string, at time.Time, check func(context.Context) error) (DeleteEndpointResult, error)

// deleteDeps are the parts deleteEndpoint needs, so that it runs without servers in a test.
type deleteDeps struct {
	Ledger  policyapply.ReceivedLedger
	Keys    createKeys
	Issued  issueRecord
	Remover policyapply.EndpointRemover
	Cluster policyapply.Cluster
	Owner   string
	Account string
	Trust   apply.Trust
	Limits  []listset.ServerLimits
	Servers int
	URLs    map[string]string // server name -> client URL, for the rows of a partial write
}

// LockPolicy takes the ledger lock of this session, waiting while another run has it, and returns its release. A
// delete takes it before it calls DeleteEndpoint and releases it once the directory record is gone.
func (s *Session) LockPolicy(ctx context.Context) (func(), error) { return s.ledger.Lock(ctx) }

// DeleteEndpoint removes the endpoint addr from the policy in force, as REQ-010 says, the inverse of CreateEndpoint. The
// caller holds the ledger lock (LockPolicy), which is not taken again here. It checks that the lock is held and that gen is still in force and that no generation is pending, lowers the file in force
// again without the endpoint, and calls run with a write function. run is the caller's guarded removal: it calls write
// at the right point, and the caller keeps the ledger lock until what run does after the write (the directory purge) is
// done, so that a policy apply cannot put the key back first. write pushes the account record without the
// endpoint's keys and replaces the record in force at the same generation. The result is that of the last successful
// write (zero if run never called it); run's error comes back unwrapped. Errors: *CreateMovedError, *CreatePendingError,
// policyapply.ErrNoReceivedInForce, *listset.TemplateChangeError, *CreateRecordError, *CreateKeyError (the endpoint is
// in force, and neither the key store nor the record in force names its scoped key), *CreateSizeError,
// *policyapply.PartialWriteError. The key-store lock is taken after the ledger lock and held across the account write.
func (s *Session) DeleteEndpoint(ctx context.Context, addr string, gen uint64, run func(ctx context.Context, write DeleteWriteFunc) error) (DeleteEndpointResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.iss.Ctx = ctx
	return deleteEndpoint(ctx, deleteDeps{
		Ledger: s.ledger, Keys: s.ks, Remover: s.iss, Cluster: s.cl, Owner: s.cfg.Owner, Account: s.account,
		Trust: s.trust, Limits: s.limits, Servers: s.servers, URLs: s.urls, Issued: s.adm,
	}, addr, gen, run)
}

// deleteRecord is committedScopedKeys for a delete. With the endpoint's key file missing, the keys compared for it are the
// ones the removal takes (committed): another tool's key under its name stays in the account, whatever became of it.
func deleteRecord(d deleteDeps, inForce *listset.Compiled, committed []string, base, sender, user string) error {
	var missing *CreateKeyError
	if len(committed) == 0 || !errors.As(storedKey(d.Keys, sender), &missing) {
		return committedScopedKeys(d.Ledger, d.Keys, inForce, base, sender, user)
	}
	others := *inForce
	others.Endpoints = slices.DeleteFunc(slices.Clone(inForce.Endpoints), func(e listset.EndpointTemplate) bool { return e.Sender == sender })
	var differs []string
	var re *CreateRecordError
	if err := committedScopedKeys(d.Ledger, d.Keys, &others, base, sender, user); errors.As(err, &re) {
		differs = re.Differs
	} else if err != nil {
		return err
	}
	tok, err := d.Ledger.InForceJWT()
	if err != nil {
		return err
	}
	want, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return fmt.Errorf("the account record in force does not decode: %w", err)
	}
	have, err := jwt.DecodeAccountClaims(base)
	if err != nil {
		return fmt.Errorf("the account record the servers hold does not decode: %w", err)
	}
	_, revoked := have.Revocations[apply.RevocationKey(user)]
	for _, k := range committed {
		committedScope, _ := want.SigningKeys.GetScope(k)
		switch held, ok := have.SigningKeys.GetScope(k); {
		case !ok:
			if !revoked { // revoked: an earlier run of this delete removed it
				differs = append(differs, sender+": its scoped key is missing")
			}
		case policyapply.ScopeKey(held) != policyapply.ScopeKey(committedScope):
			differs = append(differs, sender+": its scoped key has other settings")
		}
	}
	if len(differs) > 0 {
		return &CreateRecordError{Differs: differs}
	}
	return nil
}

// storedKey is nil when the key store holds a scoped key of sender. For an endpoint in force whose key the record in
// force does not name either, nothing says which key of the account to remove.
func storedKey(keys createKeys, sender string) error {
	kp, err := keys.EndpointKey(sender, false)
	if errors.Is(err, ctlkeys.ErrNoEndpointKey) {
		return &CreateKeyError{Sender: sender, Missing: true}
	}
	if err != nil {
		return fmt.Errorf("the scoped key of %s: %w", sender, err)
	}
	kp.Wipe()
	return nil
}

func deleteEndpoint(ctx context.Context, d deleteDeps, sender string, gen uint64, run func(ctx context.Context, write DeleteWriteFunc) error) (DeleteEndpointResult, error) {
	if err := d.Ledger.CheckLease(ctx); err != nil {
		return DeleteEndpointResult{}, fmt.Errorf("the policy lock is not held: %w", err)
	}

	cur, err := d.Ledger.InForce()
	if err != nil {
		return DeleteEndpointResult{}, err
	}
	if cur.Generation != gen {
		return DeleteEndpointResult{}, &CreateMovedError{Expected: gen, Now: cur.Generation}
	}
	if gen == 0 || gen > math.MaxInt {
		return DeleteEndpointResult{}, fmt.Errorf("no policy is in force (generation %d)", gen)
	}
	if pend, ok, err := d.Ledger.Pending(); err != nil {
		return DeleteEndpointResult{}, err
	} else if ok && pend.Generation > cur.Generation {
		return DeleteEndpointResult{}, &CreatePendingError{Generation: pend.Generation}
	}
	rcv, err := d.Ledger.InForceReceived()
	if err != nil {
		return DeleteEndpointResult{}, err
	}
	gf, err := listset.DecodeGroups(rcv)
	if err != nil {
		return DeleteEndpointResult{}, fmt.Errorf("the policy file in force does not decode: %w", err)
	}
	inLS, ok, err := d.Ledger.InForceListSet()
	if err != nil {
		return DeleteEndpointResult{}, err
	}
	if !ok {
		return DeleteEndpointResult{}, fmt.Errorf("%w: generation %d", policyapply.ErrNoInForceListSet, gen)
	}
	inC, err := listset.Compile(inLS)
	if err != nil {
		return DeleteEndpointResult{}, fmt.Errorf("compile the list set in force (generation %d): %w", gen, err)
	}
	if parts := strings.Split(sender, "."); len(parts) != 3 || parts[0] != d.Owner {
		return DeleteEndpointResult{}, fmt.Errorf("endpoint %q is not an address of owner %q", sender, d.Owner)
	}

	// A rerun: the endpoint is already out of the list set in force (an earlier run replaced the record, and only the
	// account key or the directory record may be left). Otherwise it leaves, and the record is replaced after the write.
	// The endpoints in force less this one, and no other, as create lowers them: one that only the directory lists has
	// no scoped key here, so it stays as it is until the next apply.
	senderWasInForce := false
	var endpoints []string
	for _, e := range inC.Endpoints {
		endpoints = append(endpoints, e.Sender)
		if e.Sender == sender {
			senderWasInForce = true
		}
	}
	next, nextLS := inC, inLS
	if senderWasInForce {
		leave, err := listset.EndpointLeave(gf, endpoints, sender, inC)
		if err != nil {
			return DeleteEndpointResult{}, err
		}
		next, nextLS = leave.Next, leave.ListSet
		nextLS.Base = inLS.Base // the same generation: the base it was stored at
	}

	newRec := func() listset.Record {
		rec := cur
		rec.Content = listset.DigestListSet(nextLS)
		rec.Signed = listset.DigestCompiled(next)
		return rec
	}
	var last DeleteEndpointResult
	// The write may cancel earlier keys, so a damaged entry of another key does not stop it, as in cancelKeys.
	var record policyapply.IssuedKeys
	if d.Issued != nil {
		record = damagedToo{d.Issued}
	}
	write := func(ctx context.Context, users []string, at time.Time, check func(context.Context) error) (DeleteEndpointResult, error) {
		user := users[0]
		// The account is read, written and proved under the key-store lock, as a create does it. Lock order: the ledger
		// lock, then the name's lock, then this one. The removal calls this write in place of revokeUsers, so nothing
		// under it takes it again.
		var w policyapply.EndpointWritten
		putBack := 0
		err := d.Keys.WriteAccount(keyLockWait, func() (err error) {
			committed, err := committedKeys(d.Ledger, inC, sender)
			if err != nil {
				return err
			}
			var kept []string
			if !senderWasInForce {
				if kept, err = recordedKeys(d.Ledger, sender); err != nil {
					return err
				}
			}
			inJWT, err := d.Ledger.InForceJWT()
			if err != nil {
				return err
			}
			owed, err := policyapply.ReadOwedRevocations(ctx, inJWT, record, users, at)
			if err != nil {
				return err
			}
			w, err = policyapply.DeleteEndpoint(ctx, policyapply.DeleteEndpointInput{
				Cluster: d.Cluster, Issuer: d.Remover, Sender: sender, User: user, At: at, Committed: committed, Gone: !senderWasInForce, Kept: kept, Owed: owed, Owner: d.Owner, Account: d.Account,
				Trust: d.Trust, Limits: d.Limits, Servers: d.Servers,
				// check is the caller's last step before the push, between two asks of the lease, as in revokeWrite.
				BeforeCompare: func(ctx context.Context) error {
					if err := d.Ledger.CheckLease(ctx); err != nil {
						return err
					}
					if err := check(ctx); err != nil {
						return err
					}
					return d.Ledger.CheckLease(ctx)
				},
				// The record written becomes the one in force: nothing mash put in it may be missing from it, but
				// for this endpoint's own removal by an earlier run.
				CheckBase: func(base string) error {
					if err := deleteRecord(d, inC, committed, base, sender, user); err != nil {
						return err
					}
					var err error
					if putBack, err = putBackCount(base, owed, users); err != nil {
						return err
					}
					if !senderWasInForce || len(committed) > 0 {
						return nil // one not in force may have no scoped key: then only its user key is revoked
					}
					return storedKey(d.Keys, sender)
				},
				// The record that follows the push must fit the ledger: refuse before the servers lose the key.
				BeforePush: func(tok string) error {
					return d.Ledger.CheckReplaceSize(newRec(), policyapply.InForceDetail{JWT: tok, ListSet: &nextLS, Received: rcv})
				},
			})
			return err
		})
		if err != nil {
			var se *policyapply.EndpointSizeError
			if errors.As(err, &se) {
				return DeleteEndpointResult{}, &CreateSizeError{EndpointSizeError: se, Limit: accountLimit(d.Limits)}
			}
			var pe *policyapply.PartialWriteError
			if errors.As(err, &pe) && pe.URLs == nil {
				pe.URLs = d.URLs
			}
			return DeleteEndpointResult{}, err
		}
		// w.Token is the record pushed, or, on a rerun (Done), the one the servers agree on. When the endpoint was not in
		// force the record in force is kept, and so is its JWT.
		if !w.Done || senderWasInForce {
			if err := d.Ledger.ReplaceInForce(ctx, gen, newRec(), policyapply.InForceDetail{JWT: w.Token, ListSet: &nextLS, Received: rcv}); err != nil {
				return DeleteEndpointResult{}, fmt.Errorf("the account was written but the policy record was not updated: %w", err)
			}
		}
		res := DeleteEndpointResult{Proved: w.Proved, Servers: d.Servers, Done: w.Done, Generation: int(gen),
			ByApplied: w.ByApplied, ByStored: w.ByStored}
		if !w.Done {
			res.PutBack = putBack
		}
		if res.Servers == 0 {
			res.Proved = res.Servers
		}
		last = res
		return res, nil
	}
	err = run(ctx, write)
	return last, err
}

// committedKeys are the scoped keys the account record in force names for sender with the template the list set in force
// gives it, which is how mash writes its own. A key of the same role with another template is another tool's. An
// endpoint that is not in that list set has none.
func committedKeys(ledger policyapply.ReceivedLedger, inForce *listset.Compiled, sender string) ([]string, error) {
	i := slices.IndexFunc(inForce.Endpoints, func(e listset.EndpointTemplate) bool { return e.Sender == sender })
	if i < 0 {
		return nil, nil
	}
	tok, err := ledger.InForceJWT()
	if err != nil {
		return nil, err
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return nil, fmt.Errorf("the account record in force does not decode: %w", err)
	}
	var keys []string
	for _, k := range ac.SigningKeys.Keys() {
		want := jwt.NewUserScope()
		want.Key, want.Role, want.Template.Permissions = k, sender, inForce.Endpoints[i].Permissions
		if sc, _ := ac.SigningKeys.GetScope(k); policyapply.ScopeKey(sc) == policyapply.ScopeKey(want) {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// recordedKeys are the scoped keys under the role sender that the account record in force holds.
func recordedKeys(ledger policyapply.ReceivedLedger, sender string) ([]string, error) {
	tok, err := ledger.InForceJWT()
	if err != nil {
		return nil, err
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return nil, fmt.Errorf("the account record in force does not decode: %w", err)
	}
	var keys []string
	for _, k := range ac.SigningKeys.Keys() {
		sc, _ := ac.SigningKeys.GetScope(k)
		if us, ok := sc.(*jwt.UserScope); ok && us.Role == sender {
			keys = append(keys, k)
		}
	}
	return keys, nil
}
