//go:build !policy

package main

import (
	"io"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
)

// policyCommand is absent from a build without the policy tag: the policy engine is not linked into a release (ADR
// 0231), so `mashctl policy` is an unknown command whatever the switch says.
func policyCommand([]string, cliframe.Global, func(string) string, config.Lookup, io.Writer, io.Writer) (int, bool) {
	return 0, false
}
