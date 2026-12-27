//go:build !policy

package main

import (
	"context"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
)

// policyRenewStop is nil in a build without the policy tag: no generation above 0 is ever read there (ADR 0231), so
// renew never takes the policy path and needs no operator key.
func policyRenewStop(config.Config, func(string) string, *ctlkeys.Authority) error { return nil }

// policyRenewScopedKey, policyRecordRevokes, policyRenewDryRun, policyRenewCancel, policyRenewCancelled and
// policyRenewError are never reached without the policy tag (the generation in force is always 0). The first, third and
// fourth refuse if they ever were.
func policyRenewScopedKey(*ctlkeys.Authority, sap.Address) (string, error) {
	return "", cliframe.Failf("renew under a policy is not built into this mashctl; nothing was changed")
}

func policyRecordRevokes(context.Context, config.Config, func(string) string, *admin.Admin, string) (time.Time, error) {
	return time.Time{}, nil
}

func policyRenewDryRun(context.Context, config.Config, func(string) string, *admin.Admin, sap.Address, int, string) error {
	return cliframe.Failf("renew under a policy is not built into this mashctl; nothing was changed")
}

func policyRenewCancel(context.Context, config.Config, sap.Address, int,
	func(context.Context, reissuePush) error) (*policyReissued, bool, error) {
	return nil, false, cliframe.Failf("renew under a policy is not built into this mashctl")
}

func policyRenewCancelled(error) bool { return false }

func policyRenewError(_ sap.Address, err error, _, _ string) error { return err }
