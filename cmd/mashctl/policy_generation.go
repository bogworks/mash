//go:build policy

package main

import (
	"context"
	"errors"

	"github.com/nats-io/nats.go/jetstream"

	madmin "github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policydoc"
)

func init() { policyGeneration = readPolicyGeneration }

// readPolicyGeneration returns the reader of the generation of the policy in force for the configured owner, over the
// open admin connection (REQ-010). A deployment with no usable policy bucket setting, or no bucket, has no policy in
// force: the reader answers 0 and the issue goes as it did before policy. A failed read is an error.
func readPolicyGeneration(ctx context.Context, cfg config.Config, env func(string) string, adm *madmin.Admin) (func(context.Context) (int, error), error) {
	zero := func(context.Context) (int, error) { return 0, nil }
	bucket, err := policyapply.PolicyBucket(env(policyapply.PolicyBucketEnv), cfg.Owner)
	if err != nil {
		return zero, nil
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
		return zero, nil
	}
	if err != nil {
		return nil, err
	}
	capt := &ledgerCapture{KVLedger: ledger, account: account}
	return func(ctx context.Context) (int, error) {
		res, err := policydoc.Show(ctx, capt)
		if err != nil {
			return 0, err
		}
		return int(res.Header.InForceGeneration), nil
	}, nil
}
