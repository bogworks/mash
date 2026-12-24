//go:build !policy

package main

import (
	"context"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
)

// policyReissueStop is nil in a build without the policy tag: no generation above 0 is ever read there (ADR 0231), so
// reissue never takes the policy path and needs no operator key.
func policyReissueStop(config.Config, func(string) string, *ctlkeys.Authority) error { return nil }

// policyReissueRun is never reached without the policy tag (the generation in force is always 0). It refuses, rather
// than revoke a key the account still lists, if it ever were.
func policyReissueRun(context.Context, config.Config, func(string) string, sap.Address, int, string,
	func(func(context.Context) (nkeys.KeyPair, error), reissuePush) error) (*policyReissued, error, error) {
	return nil, nil, cliframe.Failf("reissue under a policy is not built into this mashctl; nothing was changed")
}

// policyReissueNothingPushed and policyReissueError are never reached without the policy tag.
func policyReissueNothingPushed(error) bool { return false }

func policyReissueError(_ sap.Address, err error, _, _ int, _, _ string) error { return err }
