//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/nats-io/nats.go/jetstream"

	madmin "github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/features"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
)

// policyGenerationInForce returns the generation of the policy in force for the configured owner, over the open admin
// connection (REQ-010), as the issue record of a new or reissued endpoint is to carry it. It is 0 when the policy
// switch is off, when there is no bucket, and when no generation is committed: the issue then goes as it did before
// policy. With the switch on and the bucket setting unset it is errPolicyBucketUnset: the policy in force cannot be read,
// and an issue must not guess that there is none. A pending generation is not in force; with none in force, a pending one
// is a *policyPendingError. Any failed read is an error.
func policyGenerationInForce(ctx context.Context, cfg config.Config, env func(string) string, adm *madmin.Admin) (int, error) {
	ledger, err := policyLedgerOf(ctx, cfg, env, adm)
	if err != nil || ledger == nil {
		return 0, err
	}
	// The committed record, as `policy show` reports it (policydoc.load): no list set is read or compiled here.
	rec, err := ledger.InForce()
	if err != nil {
		return 0, err
	}
	if rec.Generation == 0 {
		pend, ok, err := ledger.Pending()
		if err != nil {
			return 0, err
		}
		if ok && pend.Generation > 0 {
			return 0, &policyPendingError{generation: pend.Generation}
		}
	}
	if rec.Generation > math.MaxInt {
		return 0, fmt.Errorf("the generation in force, %d, is out of range", rec.Generation)
	}
	return int(rec.Generation), nil
}

// policyLedgerOf is the policy ledger of the configured owner over the open admin connection, or nil when the switch is
// off or there is no bucket, and so no policy.
func policyLedgerOf(ctx context.Context, cfg config.Config, env func(string) string, adm *madmin.Admin) (*policyapply.KVLedger, error) {
	// With the switch off the policy does not exist (ADR 0214), whatever a bucket holds: a stale bucket must not stamp
	// or fail an issue. This is the answer of policySwitchOn, from the configuration already loaded and the environment.
	if !cfg.Features.Has(policyFeature) && !features.Resolve(nil, env("MASH_FEATURES"), nil).Has(policyFeature) {
		return nil, nil
	}
	setting := env(policyapply.PolicyBucketEnv)
	if setting == "" {
		return nil, errPolicyBucketUnset
	}
	bucket, err := policyapply.PolicyBucket(setting, cfg.Owner)
	if err != nil {
		return nil, fmt.Errorf("cannot read the policy state: %s", config.Clean(err.Error()))
	}
	account, err := credsAccountKey(cfg.AdminCreds)
	if err != nil {
		return nil, err
	}
	js, err := jetstream.New(adm.Conn())
	if err != nil {
		return nil, err
	}
	ledger, err := policyapply.NewKVLedger(ctx, js, account, policyapply.KVLedgerOptions{Bucket: bucket})
	if errors.Is(err, policyapply.ErrNoPolicyBucket) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ledger, nil
}

// policyHoldDelete takes the policy lock for a delete under a policy, or for one finishing a killed delete (gen 0, no
// record), so that no apply lists the directory or pushes between the revocation and the removal of the record. A
// delete of a recorded endpoint that read no policy takes it with policyHoldNone instead.
// With a generation in force (gen above 0) the lock is that of the engine that writes the account, and under runs the
// removal on it (REQ-010); else under is nil. With no policy ledger there is nothing to hold. Lock order: this one,
// then the name's lock, then the key directory lock.
func policyHoldDelete(ctx context.Context, cfg config.Config, env func(string) string, adm *madmin.Admin, gen int) (under policyRemoval, release func(), err error) {
	if gen > 0 {
		eng, err := policyDeleteConnect(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		unlock, err := eng.LockPolicy(ctx)
		if err != nil {
			eng.Close()
			return nil, nil, fmt.Errorf("take the policy lock: %w", err)
		}
		under = func(ctx context.Context, addr sap.Address, again string, deprovision func(retirePush) error) (*policyDeleted, error, error) {
			return policyDeleteRun(ctx, eng, addr, gen, operatorKeyFile(cfg, env), again, deprovision)
		}
		return under, func() { unlock(); eng.Close() }, nil
	}
	ledger, err := policyLedgerOf(ctx, cfg, env, adm)
	if err != nil {
		return nil, nil, err
	}
	if ledger == nil {
		return nil, func() {}, nil
	}
	if release, err = ledger.Lock(ctx); err != nil {
		return nil, nil, fmt.Errorf("take the policy lock: %w", err)
	}
	return nil, release, nil
}

// policyDeleteStill reads the policy again under the lock of policyHoldDelete: nil when generation gen is still in force
// with none pending, else the delete's stop, worded as that of the account write.
func policyDeleteStill(ctx context.Context, cfg config.Config, env func(string) string, adm *madmin.Admin, addr sap.Address, gen int, again string) error {
	now, pending := 0, uint64(0)
	ledger, err := policyLedgerOf(ctx, cfg, env, adm)
	if err == nil && ledger != nil {
		var rec listset.Record
		if rec, err = ledger.InForce(); err == nil {
			now = int(rec.Generation)
			pend, ok, perr := ledger.Pending()
			if err = perr; ok && pend.Generation > rec.Generation {
				pending = pend.Generation
			}
		}
	}
	switch {
	case err != nil:
		return cliframe.Failf("%s: cannot read the policy in force: %s; nothing was changed", addr, madmin.RewordUnavailable(config.Clean(err.Error()))).WithWrap().WithHint(again + " --yes")
	case now != gen:
		return policyDeleteError(addr, &engine.CreateMovedError{Expected: uint64(gen), Now: uint64(now)}, "", again)
	case pending != 0:
		return policyDeleteError(addr, &engine.CreatePendingError{Generation: pending}, "", again)
	}
	return nil
}

// policyHoldNone takes the policy lock for a command that read no policy in force, and reads again under it: no apply
// pushes or commits until release is called. It is errPolicyAppeared when a generation is in force by now, and a
// *policyPendingError when one is pending. With no policy ledger there is nothing to hold.
func policyHoldNone(ctx context.Context, cfg config.Config, env func(string) string, adm *madmin.Admin) (release func(), err error) {
	ledger, err := policyLedgerOf(ctx, cfg, env, adm)
	if err != nil {
		return nil, err
	}
	if ledger == nil {
		return func() {}, nil
	}
	if release, err = ledger.Lock(ctx); err != nil {
		return nil, fmt.Errorf("take the policy lock: %w", err)
	}
	gen, err := policyGenerationInForce(ctx, cfg, env, adm)
	if err == nil && gen > 0 {
		err = errPolicyAppeared
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}
