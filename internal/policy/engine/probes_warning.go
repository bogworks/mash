package engine

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/policyapply"
)

// ProbesNotRevokedError is the error Session.Apply and Session.Finish return, joined onto the apply error (or alone
// when apply had none), when the probe and witness credentials the gate minted could not be revoked after it ended.
//
// A caller that gets this error with an applied Status (st.State applied) has a committed generation in force: the
// apply itself succeeded. The error means credentials the gate minted are still live, and the operator must clean them
// up; Credentials names their public keys. When the servers revoked them but the issue record could not be updated,
// Credentials is empty and NotRecorded names the keys: nothing is live. Detect it with errors.As.
type ProbesNotRevokedError struct {
	// Credentials is the public keys of the minted probe and witness credentials whose revocation is unconfirmed (the
	// servers could not be reached or refused), sorted. They may still be live.
	Credentials []string
	// NotRecorded is the public keys revoked on the servers whose revocation could not be recorded in the issue
	// record, sorted; they are not live.
	NotRecorded []string
	// Err is the revocation failure.
	Err error
}

func (e *ProbesNotRevokedError) Error() string { return "revoke the probes: " + e.Err.Error() }

func (e *ProbesNotRevokedError) Unwrap() error { return e.Err }

// probeLockWait is how long the revocation of the probes waits for the key directory lock when the run did not take it.
var probeLockWait = 30 * time.Second

// heldRevoker revokes under the key directory lock. A run that stopped before it took the lock has witnesses to revoke
// all the same, so it is taken here; without it nothing is written and they are reported as not revoked.
type heldRevoker struct {
	hold *ctlkeys.AccountHold
	rv   policyapply.Revoker
}

func (r heldRevoker) Revoke(ctx context.Context, pubs []string) (string, error) {
	if err := r.hold.Take(probeLockWait); err != nil {
		return "", err
	}
	return r.rv.Revoke(ctx, pubs)
}

// revokeAfterGate revokes what the sources minted and folds a failure into aerr as a *ProbesNotRevokedError: alone when
// aerr is nil, else joined onto it.
func revokeAfterGate(ctx context.Context, rv policyapply.Revoker, rec policyapply.IssueRecord, aerr error, sources ...policyapply.MintedSource) error {
	rerr := policyapply.RevokeMinted(ctx, rv, rec, time.Now(), sources...)
	if rerr == nil {
		return aerr
	}
	var ru *policyapply.RecordUpdateError
	var pe *ProbesNotRevokedError
	if errors.As(rerr, &ru) {
		keys := slices.Clone(ru.Keys)
		sort.Strings(keys)
		pe = &ProbesNotRevokedError{NotRecorded: slices.Compact(keys), Err: rerr}
	} else {
		pe = &ProbesNotRevokedError{Credentials: mintedKeys(sources), Err: rerr}
	}
	if aerr == nil {
		return pe
	}
	return errors.Join(aerr, pe)
}

func mintedKeys(sources []policyapply.MintedSource) []string {
	var pubs []string
	for _, s := range sources {
		if s != nil {
			pubs = append(pubs, s.Minted()...)
		}
	}
	sort.Strings(pubs)
	return slices.Compact(pubs)
}
