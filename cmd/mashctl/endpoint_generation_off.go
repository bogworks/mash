//go:build !policy

package main

import (
	"context"

	madmin "github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
)

// policyGenerationInForce is 0 in a build without the policy tag: the policy engine is not linked into a release (ADR
// 0231), so every issue record keeps generation 0.
func policyGenerationInForce(context.Context, config.Config, func(string) string, *madmin.Admin) (int, error) {
	return 0, nil
}

// policyHoldNone holds nothing in a build without the policy tag: there is no policy to be applied meanwhile.
func policyHoldNone(context.Context, config.Config, func(string) string, *madmin.Admin) (func(), error) {
	return func() {}, nil
}

// policyHoldDelete holds nothing in a build without the policy tag.
func policyHoldDelete(context.Context, config.Config, func(string) string, *madmin.Admin, int) (*policyAccount, func(), error) {
	return nil, func() {}, nil
}
