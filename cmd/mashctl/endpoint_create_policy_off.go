//go:build !policy

package main

import (
	"context"
	"io"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
)

// markIssuerStop and reportIssuerStop add the repair of a policy build (policy_operator_stop.go); without the policy tag
// nothing is added.
func markIssuerStop(_, shown error) error { return shown }

func reportIssuerStop(error, *epInput, cliframe.Global, config.Config, func(string) string, []string, io.Writer, io.Writer) (int, bool) {
	return 0, false
}

// policyCreateStop is nil in a build without the policy tag: no generation above 0 is ever read there (ADR 0231), so
// create never takes the policy path and needs no operator key.
func policyCreateStop(config.Config, func(string) string, *ctlkeys.Authority) error { return nil }

// policyCreateWrite is never reached without the policy tag (the generation in force is always 0). It refuses, rather
// than issue a credential that the account does not know, if it ever were.
func policyCreateWrite(context.Context, config.Config, func(string) string, sap.Address, int, string, lostKeyWay,
	func(context.Context, *policyCreated) error) (*policyCreated, bool, bool, error) {
	return nil, false, false, cliframe.Failf("create under a policy is not built into this mashctl; nothing was changed")
}
