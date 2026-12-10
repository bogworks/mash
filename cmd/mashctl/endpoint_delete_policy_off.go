//go:build !policy

package main

import (
	"context"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
)

// policyDeleteStop is nil in a build without the policy tag: no generation above 0 is ever read there (ADR 0231), so
// delete never takes the policy path and needs no operator key.
func policyDeleteStop(config.Config, func(string) string) error { return nil }

// policyDeleteRun is never reached without the policy tag (the generation in force is always 0). It refuses, rather
// than remove a key the account still lists, if it ever were.
func policyDeleteRun(context.Context, config.Config, func(string) string, sap.Address, int, string,
	func(retirePush) error) (*policyDeleted, error, error) {
	return nil, nil, cliframe.Failf("delete under a policy is not built into this mashctl; nothing was changed")
}

// policyDeleteError words a failed account write of a delete; never reached without the policy tag.
func policyDeleteError(_ sap.Address, err error, _ string) error { return err }
