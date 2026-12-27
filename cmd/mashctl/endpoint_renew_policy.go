//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
)

// policyRenewStop is the stop of a renewal under a policy without the operator key: nothing is signed or pushed. nil
// when the key is in the store.
func policyRenewStop(cfg config.Config, env func(string) string, ks *ctlkeys.Authority) error {
	return policyStop("renew", cfg, env, ks)
}

// policyRenewScopedKey is the public key of the endpoint's scoped key in the key store, which signs its credential
// under a policy. An endpoint with none is refused: the account's key never stands in for it.
func policyRenewScopedKey(ks *ctlkeys.Authority, addr sap.Address) (string, error) {
	kp, err := ks.EndpointKey(addr.String(), false)
	if errors.Is(err, ctlkeys.ErrNoEndpointKey) {
		return "", policyReissueError(addr, &engine.NotUnderPolicyError{Sender: addr.String(), Err: err}, 0, 0, "", "")
	}
	if err == nil {
		defer kp.Wipe()
		var pub string
		if pub, err = kp.PublicKey(); err == nil {
			return pub, nil
		}
	}
	return "", cliframe.Failf("cannot read the scoped key of %s: %s; nothing was changed", addr, config.Clean(err.Error())).WithWrap()
}

// policyRecordRevokes is the time the account record of the policy in force revokes the user key pub at, or zero.
func policyRecordRevokes(ctx context.Context, cfg config.Config, env func(string) string, adm *admin.Admin, pub string) (time.Time, error) {
	ledger, err := policyLedgerOf(ctx, cfg, env, adm)
	if err != nil || ledger == nil {
		return time.Time{}, err
	}
	tok, err := ledger.InForceJWT()
	if err != nil {
		return time.Time{}, err
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return time.Time{}, fmt.Errorf("the account record in force does not decode: %w", err)
	}
	at, ok := ac.Revocations[apply.RevocationKey(pub)]
	if !ok {
		return time.Time{}, nil
	}
	return time.Unix(at, 0), nil
}

// policyRenewDryRun is what the engine refuses a renewal for under its lock, read without it for a dry run: a newer
// generation pending, and an endpoint not in the list set in force. It words them as a real run does.
func policyRenewDryRun(ctx context.Context, cfg config.Config, env func(string) string, adm *admin.Admin, addr sap.Address, gen int, again string) error {
	if err := policyRenewRefused(ctx, cfg, env, adm, addr.String(), uint64(gen)); err != nil {
		return policyReissueError(addr, err, 0, 0, "", again)
	}
	return nil
}

// policyRenewRefused is that refusal as the engine's error.
func policyRenewRefused(ctx context.Context, cfg config.Config, env func(string) string, adm *admin.Admin, name string, gen uint64) error {
	ledger, err := policyLedgerOf(ctx, cfg, env, adm)
	if err != nil || ledger == nil {
		return err
	}
	pend, ok, err := ledger.Pending()
	if err != nil {
		return err
	}
	if ok && pend.Generation > gen {
		return &engine.CreatePendingError{Generation: pend.Generation}
	}
	ls, ok, err := ledger.InForceListSet()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: generation %d", policyapply.ErrNoInForceListSet, gen)
	}
	compiled, err := listset.Compile(ls)
	if err != nil {
		return fmt.Errorf("compile the list set in force (generation %d): %w", gen, err)
	}
	for _, e := range compiled.Endpoints {
		if e.Sender == name {
			return nil
		}
	}
	return &engine.NotUnderPolicyError{Sender: name}
}

// policyRenewCancel calls run under the engine's policy lock, with the engine's write that revokes user keys of the
// endpoint. ran is false when the engine did not call run: err is then its own reason, and nothing was pushed. Else err
// is run's, and out is what the write did (nil when it never succeeded). The engine's pending generation is a
// *policyPendingError, as renew's other reads of the policy give it.
func policyRenewCancel(ctx context.Context, cfg config.Config, addr sap.Address, gen int,
	run func(ctx context.Context, push reissuePush) error) (out *policyReissued, ran bool, err error) {
	eng, err := policyReissueConnect(ctx, cfg)
	if err != nil {
		return nil, false, err
	}
	defer eng.Close()
	var runErr error
	_, err = eng.ReissueEndpoint(ctx, addr.String(), uint64(gen), func(ctx context.Context, _ func(context.Context) (nkeys.KeyPair, error), write engine.ReissueWriteFunc) error {
		ran = true
		runErr = run(ctx, func(ctx context.Context, users []string, at time.Time, record func(context.Context) error) error {
			w, err := write(ctx, users, at, record)
			if err == nil {
				out = &policyReissued{proved: w.Proved, servers: w.Servers, wrote: !w.Done, putBack: w.PutBack}
			}
			return err
		})
		return runErr
	})
	var (
		pd *engine.CreatePendingError
		mv *engine.CreateMovedError
	)
	switch {
	case ran:
		return out, true, runErr
	case errors.As(err, &pd):
		err = &policyPendingError{generation: pd.Generation}
	case errors.As(err, &mv): // its own text speaks of a create
		err = fmt.Errorf("generation %d was applied by another run", mv.Now)
	case err == nil:
		err = errors.New("the account write did not finish")
	}
	return nil, false, err
}

// policyRenewCancelled reports whether err came after every server had confirmed that the old credential is cancelled.
func policyRenewCancelled(err error) bool {
	var le *engine.LedgerUpdateError
	return errors.As(err, &le)
}

// policyRenewError words a failed cancellation: by then the new credential is in use.
func policyRenewError(addr sap.Address, err error, keyFile, again string) error {
	var (
		pe *policyapply.PartialWriteError
		le *engine.LedgerUpdateError
	)
	what := "the old one was not cancelled on every server"
	switch {
	case errors.As(err, &pe) && pe.KeptPrevious:
		lines := []string{"error: " + rejectedHead, "  " + addr.String() + ": the old credential is not cancelled"}
		return rejectedStopped(lines, pe, keyFile, again)
	case errors.As(err, &le):
		what = "the old one is cancelled on every server but the policy record was not updated"
	case policyReissueNothingPushed(err):
		what = "the old one is not cancelled"
	}
	return cliframe.Failf("%s uses the new credential, but %s: %s; run the same command again", addr, what, config.Clean(err.Error())).
		WithHint(again).WithWrap()
}
