package engine

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/bogworks/mash/internal/policyapply"
)

// ProbesNotRevokedError is the error Session.Apply and Session.Finish return, joined onto the apply error (or alone
// when apply had none), when the probe and witness credentials the gate minted could not be revoked after it ended.
//
// A caller that gets this error with an applied Status (st.State applied) has a committed generation in force: the
// apply itself succeeded. The error means credentials the gate minted are still live, and the operator must clean them
// up; Credentials names their public keys. Detect it with errors.As.
type ProbesNotRevokedError struct {
	// Credentials is the public keys of the minted probe and witness credentials that could not be revoked, sorted.
	Credentials []string
	// Err is the revocation failure.
	Err error
}

func (e *ProbesNotRevokedError) Error() string { return "revoke the probes: " + e.Err.Error() }

func (e *ProbesNotRevokedError) Unwrap() error { return e.Err }

// revokeAfterGate revokes what the sources minted and folds a failure into aerr as a *ProbesNotRevokedError: alone when
// aerr is nil, else joined onto it.
func revokeAfterGate(ctx context.Context, rv policyapply.Revoker, rec policyapply.IssueRecord, aerr error, sources ...policyapply.MintedSource) error {
	rerr := policyapply.RevokeMinted(ctx, rv, rec, time.Now(), sources...)
	if rerr == nil {
		return aerr
	}
	var pubs []string
	for _, s := range sources {
		if s != nil {
			pubs = append(pubs, s.Minted()...)
		}
	}
	sort.Strings(pubs)
	pe := &ProbesNotRevokedError{Credentials: slices.Compact(pubs), Err: rerr}
	if aerr == nil {
		return pe
	}
	return errors.Join(aerr, pe)
}
