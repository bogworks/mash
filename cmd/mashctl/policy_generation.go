//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/nats-io/nats.go/jetstream"

	madmin "github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/features"
	"github.com/bogworks/mash/internal/policyapply"
)

// policyGenerationInForce returns the generation of the policy in force for the configured owner, over the open admin
// connection (REQ-010), as the issue record of a new or reissued endpoint is to carry it. It is 0 when the policy
// switch is off, when there is no bucket, and when no generation is committed: the issue then goes as it did before
// policy. With the switch on and the bucket setting unset it is errPolicyBucketUnset: the policy in force cannot be read,
// and an issue must not guess that there is none. A pending generation is not in force; with none in force, a pending one
// is a *policyPendingError. Any failed read is an error.
func policyGenerationInForce(ctx context.Context, cfg config.Config, env func(string) string, adm *madmin.Admin) (int, error) {
	// With the switch off the policy does not exist (ADR 0214), whatever a bucket holds: a stale bucket must not stamp
	// or fail an issue. This is the answer of policySwitchOn, from the configuration already loaded and the environment.
	if !cfg.Features.Has(policyFeature) && !features.Resolve(nil, env("MASH_FEATURES"), nil).Has(policyFeature) {
		return 0, nil
	}
	setting := env(policyapply.PolicyBucketEnv)
	if setting == "" {
		return 0, errPolicyBucketUnset
	}
	bucket, err := policyapply.PolicyBucket(setting, cfg.Owner)
	if err != nil {
		return 0, fmt.Errorf("cannot read the policy state: %s", config.Clean(err.Error()))
	}
	account, err := credsAccountKey(cfg.AdminCreds)
	if err != nil {
		return 0, err
	}
	js, err := jetstream.New(adm.Conn())
	if err != nil {
		return 0, err
	}
	ledger, err := policyapply.NewKVLedger(ctx, js, account, policyapply.KVLedgerOptions{Bucket: bucket})
	if errors.Is(err, policyapply.ErrNoPolicyBucket) {
		return 0, nil
	}
	if err != nil {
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
