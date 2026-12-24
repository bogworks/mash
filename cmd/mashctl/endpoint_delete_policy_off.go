//go:build !policy

package main

import (
	"context"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
)

// policyDeleteStop is nil in a build without the policy tag: no generation above 0 is ever read there (ADR 0231), so
// delete never takes the policy path and needs no operator key.
func policyDeleteStop(config.Config, func(string) string) error { return nil }

// policyDeleteHalfCreated is nil in a build without the policy tag: there is no policy record to name the address.
func policyDeleteHalfCreated(context.Context, config.Config, func(string) string, *admin.Admin, sap.Address, string) error {
	return nil
}

// policyCancelError words a failed cancellation of earlier keys; never reached without the policy tag.
func policyCancelError(_ sap.Address, err error, _ string, _ int, _ bool, _, _ string) error {
	return err
}

// policyDeleteError words a failed account write of a delete; never reached without the policy tag.
func policyDeleteError(_ sap.Address, err error, _ int, _, _ string) error { return err }

// operatorKeyFile is only shown by the policy path's errors; never reached without the policy tag.
func operatorKeyFile(config.Config, func(string) string) string { return "" }
