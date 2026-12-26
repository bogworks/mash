package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policyserve"
	"github.com/bogworks/mash/internal/store"
)

var _ policyapply.UserRevoker = (*policyserve.Issuer)(nil)

// NotUnderPolicyError: the endpoint is not under the policy in force (it is not in the list set, or the key store holds
// no scoped key for it), so a reissue cannot sign its credential. Nothing was changed. Err is the cause when there is one.
type NotUnderPolicyError struct {
	Sender string
	Err    error
}

func (e *NotUnderPolicyError) Error() string {
	msg := "endpoint " + e.Sender + " is not under the policy in force: it has no scoped key"
	if e.Err != nil {
		msg += " (" + e.Err.Error() + ")"
	}
	return msg
}

func (e *NotUnderPolicyError) Unwrap() error { return e.Err }

// LedgerUpdateError: the account record was pushed and proved on every server (the old key is revoked everywhere) but
// the policy record in force could not be updated. Running the command again finishes it.
type LedgerUpdateError struct{ Err error }

func (e *LedgerUpdateError) Error() string {
	return "the account was written but the policy record was not updated: " + e.Err.Error()
}
func (e *LedgerUpdateError) Unwrap() error { return e.Err }

// PushError wraps a failure of the account write that came after the push began (the push itself, or the proof of it):
// the old key may be revoked on some servers. A failure before the push is not wrapped, and nothing was pushed.
type PushError struct{ Err error }

func (e *PushError) Error() string { return e.Err.Error() }
func (e *PushError) Unwrap() error { return e.Err }

// ReissueEndpointResult is what the account write of an endpoint reissue did.
type ReissueEndpointResult struct {
	// Proved is the number of servers proved to apply the account record, and Servers the number of servers asked.
	Proved, Servers int
	// ByApplied and ByStored name the servers proved by the record they apply and by the record they store.
	ByApplied, ByStored []string
	// Done is true when the account already revoked the user key at or after the time asked (a rerun): nothing was pushed.
	Done bool
	// Generation is the generation in force; a reissue changes the record at the same generation.
	Generation int
	// PutBack is how many lost revocations of other keys the write put back; 0 when Done.
	PutBack int
}

// ReissueWritten is what one call of a ReissueWriteFunc did.
type ReissueWritten struct {
	Proved, Servers     int
	ByApplied, ByStored []string // the servers proved by the record they apply, and by the record they store
	Done                bool
	PutBack             int // as in ReissueEndpointResult
}

// ReissueWriteFunc revokes user keys of the endpoint in the account of the policy in force, in one operator-signed push
// proved on every server (the scoped key stays), and replaces the record in force at the same generation. users are the
// old user key and the earlier ones a server accepts again, and at is the time of the revocation. It calls record as the
// last step before the push, may call it again if it tries the write again, and pushes nothing when record fails.
type ReissueWriteFunc func(ctx context.Context, users []string, at time.Time, record func(context.Context) error) (ReissueWritten, error)

// issueRecord is the issue record (admin.Admin), read whole or without its damaged entries.
type issueRecord interface {
	policyapply.IssuedKeys
	IssuedReadable(ctx context.Context) (recs []store.Issued, present bool, damaged []error, err error)
}

// damagedToo is an issue record whose damaged entries stop no read: the key of one still counts as mash's, so that a
// committed revocation of it is required like any other.
type damagedToo struct{ issueRecord }

func (d damagedToo) Issued(ctx context.Context) ([]store.Issued, bool, error) {
	recs, present, damaged, err := d.IssuedReadable(ctx)
	if err != nil {
		return nil, present, err
	}
	for _, e := range damaged {
		var de *admin.DamagedEntryError
		if !errors.As(e, &de) {
			return nil, present, e
		}
		recs = append(recs, store.Issued{PublicKey: de.Key})
	}
	return recs, present, nil
}

// reissueDeps are the parts reissueEndpoint needs, so that it runs without servers in a test.
type reissueDeps struct {
	Ledger  policyapply.ReceivedLedger
	Keys    createKeys
	Issued  issueRecord
	Revoker policyapply.UserRevoker
	Cluster policyapply.Cluster
	Owner   string
	Account string
	Trust   apply.Trust
	Limits  []listset.ServerLimits
	Servers int
	URLs    map[string]string // server name -> client URL, for the rows of a partial write
}

// ReissueEndpoint reissues the credential of the endpoint addr under the policy in force. It takes the ledger lock,
// checks that gen is still in force and that no generation is pending, and refuses, without calling run, an endpoint
// that is not in the list set in force or has no scoped key. Then it calls run with a loader of the scoped key (a fresh
// pair each call, which the caller wipes) and a write function. write revokes the keys given and replaces the record
// in force at the same generation; the list set does not change. The ledger lock stays held until run returns. The
// result is that of the last successful write (zero if run never called it); run's error comes back unwrapped. Errors:
// *CreateMovedError, *CreatePendingError, policyapply.ErrNoReceivedInForce, *NotUnderPolicyError, *CreateRecordError,
// *CreateSizeError, *policyapply.PartialWriteError, *PushError (a failure after the push began) and *LedgerUpdateError (the push was
// proved, the ledger update failed). Any other error from write came before the push: nothing was pushed.
func (s *Session) ReissueEndpoint(ctx context.Context, addr string, gen uint64, run func(ctx context.Context, scoped func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error) (ReissueEndpointResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.iss.Ctx = ctx
	return reissueEndpoint(ctx, s.reissueDeps(), addr, gen, run)
}

// CancelKeys revokes users, earlier keys of the endpoint addr that a server accepts again, in the account of the policy
// in force: one push proved on every server, with the record in force replaced at the same generation, as a reissue
// does it. check is the caller's last step before the push: nothing is pushed when it fails, and it is not called when
// there is nothing to push. The endpoint itself may be deleted already. The caller holds the ledger lock (LockPolicy).
// Errors are those of the write of ReissueEndpoint, and *CreateMovedError, *CreatePendingError and policyapply.ErrNoReceivedInForce.
func (s *Session) CancelKeys(ctx context.Context, addr string, gen uint64, users []string, at time.Time, check func(context.Context) error) (ReissueWritten, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.iss.Ctx = ctx
	return cancelKeys(ctx, s.reissueDeps(), addr, gen, users, at, check)
}

func cancelKeys(ctx context.Context, d reissueDeps, addr string, gen uint64, users []string, at time.Time,
	check func(context.Context) error) (ReissueWritten, error) {
	if err := d.Ledger.CheckLease(ctx); err != nil {
		return ReissueWritten{}, fmt.Errorf("the policy lock is not held: %w", err)
	}
	in, err := readInForce(d.Ledger, gen)
	if err != nil {
		return ReissueWritten{}, err
	}
	d.Issued = damagedToo{d.Issued} // a damaged entry of another key does not stop the repair (ADR 0269)
	return revokeWrite(ctx, d, in, addr, users, at, true, check)
}

func (s *Session) reissueDeps() reissueDeps {
	return reissueDeps{
		Ledger: s.ledger, Keys: s.ks, Revoker: s.iss, Cluster: s.cl, Owner: s.cfg.Owner, Account: s.account,
		Trust: s.trust, Limits: s.limits, Servers: s.servers, URLs: s.urls, Issued: s.adm,
	}
}

func reissueEndpoint(ctx context.Context, d reissueDeps, sender string, gen uint64, run func(ctx context.Context, scoped func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error) (ReissueEndpointResult, error) {
	unlock, err := d.Ledger.Lock(ctx)
	if err != nil {
		return ReissueEndpointResult{}, fmt.Errorf("take the policy lock: %w", err)
	}
	defer unlock()

	in, err := readInForce(d.Ledger, gen)
	if err != nil {
		return ReissueEndpointResult{}, err
	}
	if parts := strings.Split(sender, "."); len(parts) != 3 || parts[0] != d.Owner {
		return ReissueEndpointResult{}, fmt.Errorf("endpoint %q is not an address of owner %q", sender, d.Owner)
	}
	inForce := false
	for _, e := range in.compiled.Endpoints {
		if e.Sender == sender {
			inForce = true
		}
	}
	if !inForce {
		return ReissueEndpointResult{}, &NotUnderPolicyError{Sender: sender}
	}
	probe, err := d.Keys.EndpointKey(sender, false)
	if err != nil {
		return ReissueEndpointResult{}, &NotUnderPolicyError{Sender: sender, Err: err}
	}
	probe.Wipe()

	scoped := func(context.Context) (nkeys.KeyPair, error) { return d.Keys.EndpointKey(sender, false) }
	var last ReissueEndpointResult
	write := func(ctx context.Context, users []string, at time.Time, record func(context.Context) error) (ReissueWritten, error) {
		out, err := revokeWrite(ctx, d, in, sender, users, at, false, record)
		if err == nil {
			last = ReissueEndpointResult{Proved: out.Proved, Servers: out.Servers, Done: out.Done, Generation: int(gen),
				ByApplied: out.ByApplied, ByStored: out.ByStored, PutBack: out.PutBack}
		}
		return out, err
	}
	err = run(ctx, scoped, write)
	return last, err
}

// inForceState is the generation in force as an account write at that generation needs it.
type inForceState struct {
	rec      listset.Record
	received []byte
	listSet  listset.ListSet
	compiled *listset.Compiled
}

// readInForce reads generation gen from the ledger, under its lock: an error when another one is in force, when one is
// pending, and when a part of it is not kept.
func readInForce(ledger policyapply.ReceivedLedger, gen uint64) (inForceState, error) {
	cur, err := ledger.InForce()
	if err != nil {
		return inForceState{}, err
	}
	if cur.Generation != gen {
		return inForceState{}, &CreateMovedError{Expected: gen, Now: cur.Generation}
	}
	if gen == 0 || gen > math.MaxInt {
		return inForceState{}, fmt.Errorf("no policy is in force (generation %d)", gen)
	}
	if pend, ok, err := ledger.Pending(); err != nil {
		return inForceState{}, err
	} else if ok && pend.Generation > cur.Generation {
		return inForceState{}, &CreatePendingError{Generation: pend.Generation}
	}
	rcv, err := ledger.InForceReceived()
	if err != nil {
		return inForceState{}, err
	}
	inLS, ok, err := ledger.InForceListSet()
	if err != nil {
		return inForceState{}, err
	}
	if !ok {
		return inForceState{}, fmt.Errorf("%w: generation %d", policyapply.ErrNoInForceListSet, gen)
	}
	inC, err := listset.Compile(inLS)
	if err != nil {
		return inForceState{}, fmt.Errorf("compile the list set in force (generation %d): %w", gen, err)
	}
	return inForceState{rec: cur, received: rcv, listSet: inLS, compiled: inC}, nil
}

// revokeWrite revokes users, keys of the endpoint sender, at time at in one account write, proved on every server, and
// replaces the record in force at the same generation. The caller holds the ledger lock. record is called as the last
// step before the push. The same write puts back every revocation mash made that the account lost. keysOnly is as in
// policyapply.RevokeUsersInput. The errors are those of ReissueEndpoint's write.
func revokeWrite(ctx context.Context, d reissueDeps, in inForceState, sender string, users []string, at time.Time, keysOnly bool,
	record func(context.Context) error) (ReissueWritten, error) {
	// The account is read, written and proved under the key-store lock, as a delete does it. Lock order: the ledger
	// lock, then the name's lock, then this one.
	var w policyapply.EndpointWritten
	putBack := 0
	err := d.Keys.WriteAccount(keyLockWait, func() (err error) {
		inJWT, err := d.Ledger.InForceJWT()
		if err != nil {
			return err
		}
		owed, err := policyapply.ReadOwedRevocations(ctx, inJWT, d.Issued, users, at)
		if err != nil {
			return err
		}
		w, err = policyapply.RevokeEndpointUsers(ctx, policyapply.RevokeUsersInput{
			Cluster: d.Cluster, Issuer: d.Revoker, Sender: sender, Users: users, At: at, KeysOnly: keysOnly, Owed: owed, Owner: d.Owner, Account: d.Account,
			Trust: d.Trust, Limits: d.Limits, Servers: d.Servers,
			// record is the caller's last step before the push: after every check that can refuse with nothing
			// changed but the compare, which nothing that waits may follow. The lease is asked before it, so that a
			// lost one records nothing, and again after it, since the write of a record can take long.
			BeforeCompare: func(ctx context.Context) error {
				if err := d.Ledger.CheckLease(ctx); err != nil {
					return err
				}
				if err := record(ctx); err != nil {
					return err
				}
				return d.Ledger.CheckLease(ctx)
			},
			// The record written becomes the one in force: nothing mash put in it may be missing from it. A reissue
			// removes no key, so no endpoint is excepted.
			CheckBase: func(base string) error {
				if err := committedScopedKeys(d.Ledger, d.Keys, in.compiled, base, "", ""); err != nil {
					return err
				}
				var err error
				putBack, err = putBackCount(base, owed, users)
				return err
			},
			// The record that follows the push must fit the ledger: refuse before the servers change.
			BeforePush: func(tok string) error {
				return d.Ledger.CheckReplaceSize(in.rec, policyapply.InForceDetail{JWT: tok, ListSet: &in.listSet, Received: in.received})
			},
		})
		return err
	})
	if err != nil {
		var se *policyapply.EndpointSizeError
		if errors.As(err, &se) {
			return ReissueWritten{}, &CreateSizeError{EndpointSizeError: se, Limit: accountLimit(d.Limits)}
		}
		var pe *policyapply.PartialWriteError
		if errors.As(err, &pe) && pe.URLs == nil {
			pe.URLs = d.URLs
		}
		if pe == nil && w.Token != "" && !w.Done { // the push began
			return ReissueWritten{}, &PushError{Err: err}
		}
		return ReissueWritten{}, err
	}
	// w.Token is the record pushed, or, on a rerun (Done), the one the servers agree on. A rerun still repairs the
	// ledger when an earlier run was stopped before it replaced the record in force.
	replace := !w.Done
	if w.Done {
		inJWT, err := d.Ledger.InForceJWT()
		if err != nil {
			return ReissueWritten{}, &LedgerUpdateError{Err: err}
		}
		replace = inJWT != w.Token
	}
	if replace {
		if err := d.Ledger.ReplaceInForce(ctx, in.rec.Generation, in.rec, policyapply.InForceDetail{JWT: w.Token, ListSet: &in.listSet, Received: in.received}); err != nil {
			return ReissueWritten{}, &LedgerUpdateError{Err: err}
		}
	}
	out := ReissueWritten{Proved: w.Proved, Servers: d.Servers, Done: w.Done, ByApplied: w.ByApplied, ByStored: w.ByStored}
	if !w.Done {
		out.PutBack = putBack
	}
	if out.Servers == 0 {
		out.Proved = out.Servers
	}
	return out, nil
}
