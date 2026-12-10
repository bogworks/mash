package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policyserve"
)

var _ policyapply.UserRevoker = (*policyserve.Issuer)(nil)

// ReissueEndpointResult is what the account write of an endpoint reissue did.
type ReissueEndpointResult struct {
	// Proved is the number of servers proved to apply the account record, and Servers the number of servers asked.
	Proved, Servers int
	// Done is true when the account already revoked the user key (a rerun): nothing was pushed.
	Done bool
	// Generation is the generation in force; a reissue changes the record at the same generation.
	Generation int
}

// ReissueWritten is what one call of a ReissueWriteFunc did.
type ReissueWritten struct {
	Proved, Servers int
	Done            bool
}

// ReissueWriteFunc revokes the endpoint's old user key in the account of the policy in force, in one operator-signed
// push proved on every server (the scoped key stays), and replaces the record in force at the same generation. user is
// the old user key and at the time of the revocation.
type ReissueWriteFunc func(ctx context.Context, user string, at time.Time) (ReissueWritten, error)

// reissueDeps are the parts reissueEndpoint needs, so that it runs without servers in a test.
type reissueDeps struct {
	Ledger  policyapply.ReceivedLedger
	Keys    createKeys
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
// pair each call, which the caller wipes) and a write function. write revokes the old user key and replaces the record
// in force at the same generation; the list set does not change. The ledger lock stays held until run returns. The
// result is that of the last successful write (zero if run never called it); run's error comes back unwrapped. Errors:
// *CreateMovedError, *CreatePendingError, policyapply.ErrNoReceivedInForce, *CreateSizeError,
// *policyapply.PartialWriteError.
func (s *Session) ReissueEndpoint(ctx context.Context, addr string, gen uint64, run func(ctx context.Context, scoped func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error) (ReissueEndpointResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.iss.Ctx = ctx
	return reissueEndpoint(ctx, reissueDeps{
		Ledger: s.ledger, Keys: s.ks, Revoker: s.iss, Cluster: s.cl, Owner: s.cfg.Owner, Account: s.account,
		Trust: s.trust, Limits: s.limits, Servers: s.servers, URLs: s.urls,
	}, addr, gen, run)
}

func reissueEndpoint(ctx context.Context, d reissueDeps, sender string, gen uint64, run func(ctx context.Context, scoped func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error) (ReissueEndpointResult, error) {
	unlock, err := d.Ledger.Lock(ctx)
	if err != nil {
		return ReissueEndpointResult{}, fmt.Errorf("take the policy lock: %w", err)
	}
	defer unlock()

	cur, err := d.Ledger.InForce()
	if err != nil {
		return ReissueEndpointResult{}, err
	}
	if cur.Generation != gen {
		return ReissueEndpointResult{}, &CreateMovedError{Expected: gen, Now: cur.Generation}
	}
	if gen == 0 || gen > math.MaxInt {
		return ReissueEndpointResult{}, fmt.Errorf("no policy is in force (generation %d)", gen)
	}
	if pend, ok, err := d.Ledger.Pending(); err != nil {
		return ReissueEndpointResult{}, err
	} else if ok && pend.Generation > cur.Generation {
		return ReissueEndpointResult{}, &CreatePendingError{Generation: pend.Generation}
	}
	rcv, err := d.Ledger.InForceReceived()
	if err != nil {
		return ReissueEndpointResult{}, err
	}
	inLS, ok, err := d.Ledger.InForceListSet()
	if err != nil {
		return ReissueEndpointResult{}, err
	}
	if !ok {
		return ReissueEndpointResult{}, fmt.Errorf("%w: generation %d", policyapply.ErrNoInForceListSet, gen)
	}
	inC, err := listset.Compile(inLS)
	if err != nil {
		return ReissueEndpointResult{}, fmt.Errorf("compile the list set in force (generation %d): %w", gen, err)
	}
	if parts := strings.Split(sender, "."); len(parts) != 3 || parts[0] != d.Owner {
		return ReissueEndpointResult{}, fmt.Errorf("endpoint %q is not an address of owner %q", sender, d.Owner)
	}
	inForce := false
	for _, e := range inC.Endpoints {
		if e.Sender == sender {
			inForce = true
		}
	}
	if !inForce {
		return ReissueEndpointResult{}, fmt.Errorf("endpoint %s is not under the policy in force: it has no scoped key", sender)
	}
	probe, err := d.Keys.EndpointKey(sender, false)
	if err != nil {
		return ReissueEndpointResult{}, fmt.Errorf("endpoint %s is not under the policy in force: it has no scoped key (%v)", sender, err)
	}
	probe.Wipe()

	scoped := func(context.Context) (nkeys.KeyPair, error) { return d.Keys.EndpointKey(sender, false) }
	var last ReissueEndpointResult
	write := func(ctx context.Context, user string, at time.Time) (ReissueWritten, error) {
		w, err := policyapply.RevokeEndpointUser(ctx, policyapply.RevokeUserInput{
			Cluster: d.Cluster, Issuer: d.Revoker, Sender: sender, User: user, At: at, Owner: d.Owner, Account: d.Account,
			Trust: d.Trust, Limits: d.Limits, Servers: d.Servers,
			// The record that follows the push must fit the ledger: refuse before the servers change.
			BeforePush: func(tok string) error {
				return d.Ledger.CheckReplaceSize(cur, policyapply.InForceDetail{JWT: tok, ListSet: &inLS, Received: rcv})
			},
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
			return ReissueWritten{}, err
		}
		// On a rerun (Done) the record in force and its JWT are kept.
		if !w.Done {
			if err := d.Ledger.ReplaceInForce(ctx, gen, cur, policyapply.InForceDetail{JWT: w.Token, ListSet: &inLS, Received: rcv}); err != nil {
				return ReissueWritten{}, fmt.Errorf("the account was written but the policy record was not updated: %w", err)
			}
		}
		out := ReissueWritten{Proved: w.Proved, Servers: d.Servers, Done: w.Done}
		if out.Servers == 0 {
			out.Proved = out.Servers
		}
		last = ReissueEndpointResult{Proved: out.Proved, Servers: out.Servers, Done: out.Done, Generation: int(gen)}
		return out, nil
	}
	err = run(ctx, scoped, write)
	return last, err
}
